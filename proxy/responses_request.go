package proxy

import (
	"encoding/json"
	"fmt"
	"strings"

	"switchai/config"
)

type object = map[string]any

// Local incompatibilities skip only this candidate. Do not send a lossy
// request or include any user input in the diagnostic.
func unsupported(field string) error {
	return fmt.Errorf("%w: cannot translate %s; use a native upstream", errEndpoint, field)
}

func fields(from object, keys ...string) object {
	out := object{}
	for _, k := range keys {
		if v := from[k]; v != nil {
			out[k] = v
		}
	}
	return out
}

func responseParts(raw any) (any, error) {
	if s, ok := raw.(string); ok {
		return s, nil
	}
	if asSlice(raw) == nil {
		return nil, unsupported("message content")
	}
	parts := []any{}
	for _, v := range asSlice(raw) {
		b := asMap(v)
		switch b["type"] {
		case "input_text", "output_text", "text":
			parts = append(parts, object{"type": "text", "text": b["text"]})
		case "input_image":
			img := fields(b, "detail")
			if b["file_id"] != nil || asString(b["image_url"]) == "" {
				return nil, errImageConversion
			}
			img["url"] = b["image_url"]
			parts = append(parts, object{"type": "image_url", "image_url": img})
		default:
			return nil, unsupported("Responses content block")
		}
	}
	return parts, nil
}

// Responses function calls are separate items. Collect adjacent calls into
// one assistant turn, retaining call_id (not the response item's own id).
func fromResponses(src object, target string, in *gatewayInput) (object, error) {
	for _, key := range []string{"previous_response_id", "conversation", "prompt", "context_management", "truncation", "top_logprobs"} {
		if src[key] != nil && !(key == "truncation" && src[key] == "disabled") {
			return nil, unsupported(key)
		}
	}
	if src["background"] == true || src["store"] == true {
		return nil, unsupported("stored or background response")
	}
	req := fields(src, "model", "stream", "temperature", "top_p", "parallel_tool_calls", "user")
	if src["stream"] == true {
		req["stream_options"] = object{"include_usage": true}
	}
	if n := src["max_output_tokens"]; n != nil {
		req["max_completion_tokens"] = n
	}
	if effort := asString(asMap(src["reasoning"])["effort"]); effort != "" && effort != "none" {
		req["reasoning_effort"] = effort
	}
	if f := asMap(asMap(src["text"])["format"]); f != nil && f["type"] != "text" {
		if target != config.Chat {
			return nil, unsupported("structured output")
		}
		switch f["type"] {
		case "json_object":
			req["response_format"] = f
		case "json_schema":
			req["response_format"] = object{"type": "json_schema", "json_schema": fields(f, "name", "strict", "schema", "description")}
		default:
			return nil, unsupported("text.format")
		}
	}
	declarations, err := responseDeclarations(src, in)
	if err != nil {
		return nil, err
	}
	tools, names, err := responseTools(declarations)
	if err != nil {
		return nil, err
	}
	in.functionNames = names
	if len(tools) > 0 {
		req["tools"] = tools
	}
	if tc := src["tool_choice"]; tc != nil && !(in.skippedSearch && len(tools) == 0) {
		switch tc {
		case "none", "auto", "required":
			req["tool_choice"] = tc
		default:
			m := asMap(tc)
			if (m["type"] != "function" && m["type"] != "custom") || asString(m["name"]) == "" {
				return nil, unsupported("tool_choice")
			}
			name, err := names.wire(m)
			if err != nil {
				return nil, err
			}
			req["tool_choice"] = object{"type": "function", "function": object{"name": name}}
		}
	}
	var messages, calls []any
	if sys := asString(src["instructions"]); sys != "" {
		messages = append(messages, object{"role": "system", "content": sys})
	}
	input := asSlice(src["input"])
	if s, ok := src["input"].(string); ok {
		input = []any{object{"role": "user", "content": s}}
	}
	if input == nil {
		return nil, unsupported("input")
	}
	flush := func() {
		if len(calls) > 0 {
			messages = append(messages, object{"role": "assistant", "content": nil, "tool_calls": calls})
			calls = nil
		}
	}
	pending := map[string]string{}
	for _, raw := range input {
		item := asMap(raw)
		id := asString(item["call_id"])
		kind := asString(item["type"])
		switch kind {
		case "additional_tools":
			continue // already validated and collected by responseDeclarations
		case "function_call", "custom_tool_call":
			if id == "" || pending[id] != "" || asString(item["name"]) == "" {
				return nil, unsupported(kind)
			}
			name, err := names.wire(item)
			if err != nil {
				return nil, err
			}
			arguments := asString(item["arguments"])
			if kind == "custom_tool_call" {
				text, ok := item["input"].(string)
				if !ok {
					return nil, unsupported("custom tool input")
				}
				encoded, _ := json.Marshal(object{"input": text})
				arguments = string(encoded)
			} else {
				var args object
				if decodeJSON([]byte(arguments), &args) != nil || args == nil {
					return nil, unsupported(kind)
				}
			}
			pending[id] = kind + "_output"
			calls = append(calls, object{"id": id, "type": "function", "function": object{"name": name, "arguments": arguments}})
		case "function_call_output", "custom_tool_call_output":
			flush()
			if pending[id] != kind {
				return nil, unsupported(kind + " without matching call")
			}
			delete(pending, id)
			content, err := responseParts(item["output"])
			if err != nil {
				return nil, err
			}
			messages = append(messages, object{"role": "tool", "tool_call_id": id, "content": content})
		case "message", "":
			flush()
			switch item["role"] {
			case "system", "developer", "user", "assistant":
			default:
				return nil, unsupported("message role")
			}
			content, err := responseParts(item["content"])
			if err != nil {
				return nil, err
			}
			role := item["role"]
			if role == "developer" {
				role = "system"
			}
			messages = append(messages, object{"role": role, "content": content})
		default:
			return nil, unsupported("state reference or unsupported input item")
		}
	}
	if len(pending) > 0 {
		return nil, unsupported("incomplete tool history")
	}
	req["messages"] = messages
	if target == config.Messages {
		if req["parallel_tool_calls"] == false && req["tool_choice"] == nil && len(tools) > 0 {
			req["tool_choice"] = "auto"
		}
		return convertOpenAIToClaudeRequest(req), nil
	}
	// Chat only accepts text in tool-role messages. Move the corresponding
	// multimodal content after the entire group of parallel tool replies.
	req["messages"] = chatToolMedia(messages)
	return req, nil
}

func chatToolMedia(messages []any) []any {
	var out, media []any
	flush := func() {
		if len(media) > 0 {
			out = append(out, object{"role": "user", "content": media})
			media = nil
		}
	}
	for _, raw := range messages {
		m := asMap(raw)
		if m["role"] != "tool" {
			flush()
		} else if parts := asSlice(m["content"]); parts != nil {
			if imageBlocks(parts) > 0 {
				label := "Tool result " + asString(m["tool_call_id"])
				media = append(media, object{"type": "text", "text": label + ":"})
				media = append(media, parts...)
				m["content"] = label + " follows in the next user message."
			} else {
				m["content"] = openAIContentToText(parts)
			}
		}
		out = append(out, m)
	}
	flush()
	return out
}

func claudeBlocks(content any) []any {
	if s, ok := content.(string); ok {
		return []any{object{"type": "text", "text": s}}
	}
	return asSlice(content)
}

func validateClaudeTools(src object) error {
	for _, raw := range asSlice(src["tools"]) {
		t := asMap(raw)
		if typ := asString(t["type"]); (typ != "" && typ != "custom") || asString(t["name"]) == "" {
			return unsupported("server tool")
		}
	}
	if src["container"] != nil || src["mcp_servers"] != nil {
		return unsupported("server state")
	}
	return nil
}

func toResponsePart(b object, assistant bool) (object, error) {
	switch b["type"] {
	case "text":
		kind := "input_text"
		if assistant {
			kind = "output_text"
		}
		return object{"type": kind, "text": b["text"]}, nil
	case "image":
		image, ok := claudeImageBlockToOpenAIPart(b)
		if !ok || assistant {
			return nil, errImageConversion
		}
		return object{"type": "input_image", "image_url": asMap(asMap(image)["image_url"])["url"], "detail": "auto"}, nil
	}
	return nil, unsupported("Messages content block")
}

func toResponses(src object) (object, error) {
	if err := validateClaudeTools(src); err != nil {
		return nil, err
	}
	if len(asSlice(src["stop_sequences"])) != 0 {
		return nil, unsupported("stop_sequences")
	}
	req := fields(src, "model", "stream", "temperature", "top_p")
	req["store"] = false
	if max := src["max_tokens"]; max != nil {
		req["max_output_tokens"] = max
	}
	if s := claudeSystemToText(src["system"]); s != "" {
		req["instructions"] = s
	}
	if effort := asString(asMap(src["output_config"])["effort"]); effort != "" {
		req["reasoning"] = object{"effort": effort}
	}
	var tools, input []any
	for _, raw := range asSlice(src["tools"]) {
		t := asMap(raw)
		tool := fields(t, "name", "description")
		tool["type"] = "function"
		tool["parameters"] = t["input_schema"]
		tool["strict"] = t["strict"] == true
		tools = append(tools, tool)
	}
	if len(tools) > 0 {
		req["tools"] = tools
	}
	if tc := asMap(src["tool_choice"]); tc != nil {
		switch tc["type"] {
		case "auto", "none":
			req["tool_choice"] = tc["type"]
		case "any":
			req["tool_choice"] = "required"
		case "tool":
			req["tool_choice"] = object{"type": "function", "name": tc["name"]}
		default:
			return nil, unsupported("tool_choice")
		}
		if tc["disable_parallel_tool_use"] == true {
			req["parallel_tool_calls"] = false
		}
	}
	for _, v := range asSlice(src["messages"]) {
		msg := asMap(v)
		role := asString(msg["role"])
		if role != "assistant" && role != "user" {
			return nil, unsupported("message role")
		}
		var parts []any
		flush := func() {
			if len(parts) > 0 {
				input = append(input, object{"type": "message", "role": role, "content": parts})
				parts = nil
			}
		}
		for _, raw := range claudeBlocks(msg["content"]) {
			b := asMap(raw)
			switch b["type"] {
			case "tool_use":
				flush()
				args, err := json.Marshal(b["input"])
				if err != nil || asString(b["id"]) == "" || asString(b["name"]) == "" {
					return nil, unsupported("tool_use")
				}
				input = append(input, object{"type": "function_call", "name": b["name"], "arguments": string(args), "call_id": b["id"]})
			case "tool_result":
				flush()
				var result []any
				if b["is_error"] == true {
					result = append(result, object{"type": "input_text", "text": "Tool error:"})
				}
				for _, piece := range claudeBlocks(b["content"]) {
					part, err := toResponsePart(asMap(piece), false)
					if err != nil {
						return nil, err
					}
					result = append(result, part)
				}
				var output any = result
				if imageBlocks(result) == 0 {
					var text []string
					for _, part := range result {
						text = append(text, asString(asMap(part)["text"]))
					}
					output = strings.Join(text, "\n")
				}
				input = append(input, object{"type": "function_call_output", "call_id": b["tool_use_id"], "output": output})
			default:
				part, err := toResponsePart(b, role == "assistant")
				if err != nil {
					return nil, err
				}
				parts = append(parts, part)
			}
		}
		flush()
	}
	if len(input) == 0 {
		return nil, unsupported("empty messages")
	}
	req["input"] = input
	return req, nil
}
