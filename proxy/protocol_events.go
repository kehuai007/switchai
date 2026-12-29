package proxy

import (
	"encoding/json"
	"strconv"

	"switchai/config"
)

func (b *protocolOutput) upstreamError(raw object) {
	msg := asString(asMap(raw["error"])["message"])
	if msg == "" {
		msg = asString(raw["message"])
	}
	if msg == "" {
		msg = asString(raw["error"])
	}
	if msg == "" {
		msg = "upstream rejected request"
	}
	b.fail(msg)
}
func protocolUsage(raw object, wire string) (string, usageSnapshot) {
	root := raw
	if raw["message"] != nil && wire == config.Messages && raw["type"] == "message_start" {
		root = asMap(raw["message"])
	}
	if raw["response"] != nil && wire == config.Responses {
		root = asMap(raw["response"])
	}
	model := asString(root["model"])
	snap := extractStreamUsage(raw, wire != config.Messages)
	if wire == config.Gemini {
		model = asString(raw["modelVersion"])
		snap = geminiUsage(asMap(raw["usageMetadata"]))
	}
	return model, snap
}

func (b *protocolOutput) feed(raw object) {
	if raw["error"] != nil || raw["type"] == "error" || raw["status"] == "failed" {
		b.upstreamError(raw)
		return
	}
	if raw["type"] == "response.failed" {
		b.upstreamError(asMap(raw["response"]))
		return
	}
	model, snap := protocolUsage(raw, b.wire)
	if model != "" {
		b.model = model
	}
	snap.apply(&b.in, &b.out, &b.read, &b.write)
	switch b.wire {
	case config.Chat:
		b.chat(raw)
	case config.Messages:
		b.messages(raw)
	case config.Gemini:
		b.gemini(raw)
	case config.Responses:
		b.responsesEvent(raw)
	}
}

func (b *protocolOutput) chat(raw object) {
	choices := asSlice(raw["choices"])
	if len(choices) == 0 {
		return
	}
	choice := asMap(choices[0])
	msg := asMap(choice["message"])
	if b.stream {
		msg = asMap(choice["delta"])
	}
	if text := asString(msg["content"]) + asString(msg["refusal"]); text != "" {
		b.add("text", "", "", text, false)
	}
	for i, v := range asSlice(msg["tool_calls"]) {
		call := asMap(v)
		index, ok := asInt(call["index"])
		if !ok {
			index = i
		}
		fn := asMap(call["function"])
		key := "call" + strconv.Itoa(index)
		if _, ok := b.indices[key]; !ok && asString(fn["name"]) == "" {
			b.fail("missing tool name")
			return
		}
		b.add(key, asString(fn["name"]), asString(call["id"]), asString(fn["arguments"]), false)
	}
	if stop := asString(choice["finish_reason"]); stop != "" {
		b.stop = stop
		b.completed = true
	}
}

func (b *protocolOutput) messageBlock(index int, block object) {
	key := strconv.Itoa(index)
	switch block["type"] {
	case "text":
		b.add(key, "", "", asString(block["text"]), false)
	case "tool_use":
		args := ""
		if !b.stream || len(asMap(block["input"])) > 0 {
			v, _ := json.Marshal(block["input"])
			args = string(v)
		}
		b.add(key, asString(block["name"]), asString(block["id"]), args, false)
	case "thinking", "redacted_thinking":
	// Private reasoning isn't visible assistant text.
	default:
		b.fail("unsupported upstream message content")
	}
}
func (b *protocolOutput) messages(raw object) {
	if !b.stream {
		for i, v := range asSlice(raw["content"]) {
			b.messageBlock(i, asMap(v))
		}
		b.stop = asString(raw["stop_reason"])
		return
	}
	index, _ := asInt(raw["index"])
	delta := asMap(raw["delta"])
	switch raw["type"] {
	case "content_block_start":
		b.messageBlock(index, asMap(raw["content_block"]))
	case "content_block_delta":
		switch delta["type"] {
		case "text_delta":
			b.add(strconv.Itoa(index), "", "", asString(delta["text"]), false)
		case "input_json_delta":
			b.add(strconv.Itoa(index), "", "", asString(delta["partial_json"]), false)
		}
	case "message_delta":
		b.stop = asString(delta["stop_reason"])
	case "message_stop":
		b.completed = true
	}
}

func (b *protocolOutput) gemini(raw object) {
	if reason := asString(asMap(raw["promptFeedback"])["blockReason"]); reason != "" {
		b.fail("Gemini blocked the prompt")
		return
	}
	candidates := asSlice(raw["candidates"])
	if len(candidates) == 0 {
		return
	}
	c := asMap(candidates[0])
	for _, v := range asSlice(asMap(c["content"])["parts"]) {
		p := asMap(v)
		if p["thought"] == true {
			continue
		}
		if call := asMap(p["functionCall"]); call != nil {
			id, err := geminiToolID(b.provider, b.targetModel, asString(call["id"]), asString(p["thoughtSignature"]))
			if err != nil {
				b.fail(err.Error())
				return
			}
			args := asMap(call["args"])
			if args == nil {
				args = object{}
			}
			data, _ := json.Marshal(args)
			b.add("call"+strconv.Itoa(len(b.parts)), asString(call["name"]), id, string(data), false)
		} else if text, ok := p["text"].(string); ok {
			if text == "" {
				continue
			}
			i := len(b.parts)
			if i > 0 && b.parts[i-1].name == "" {
				i--
			}
			b.add("text"+strconv.Itoa(i), "", "", text, false)
		} else {
			b.fail("unsupported Gemini output part")
			return
		}
	}
	if reason := asString(c["finishReason"]); reason != "" {
		switch reason {
		case "STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
			b.completed = true
			b.stop = reason
		default:
			b.fail("Gemini generation failed")
		}
	}
}

func responsePartKey(index, part int) string { return strconv.Itoa(index) + "/" + strconv.Itoa(part) }
func (b *protocolOutput) responseItem(index int, item object) {
	switch item["type"] {
	case "function_call":
		b.add(strconv.Itoa(index), asString(item["name"]), asString(item["call_id"]), asString(item["arguments"]), true)
	case "message":
		for j, v := range asSlice(item["content"]) {
			part := asMap(v)
			switch part["type"] {
			case "output_text":
				b.add(responsePartKey(index, j), "", "", asString(part["text"]), true)
			case "refusal":
				b.stop = "content_filter"
				b.add(responsePartKey(index, j), "", "", asString(part["refusal"]), true)
			default:
				b.fail("unsupported Responses output content")
			}
		}
	case "reasoning":
	default:
		b.fail("unsupported Responses output item")
	}
}
func (b *protocolOutput) responsesEvent(raw object) {
	resp := raw
	if b.stream {
		index, _ := asInt(raw["output_index"])
		part, _ := asInt(raw["content_index"])
		switch raw["type"] {
		case "response.output_text.delta", "response.refusal.delta":
			if raw["type"] == "response.refusal.delta" {
				b.stop = "content_filter"
			}
			b.add(responsePartKey(index, part), "", "", asString(raw["delta"]), false)
		case "response.output_text.done":
			b.add(responsePartKey(index, part), "", "", asString(raw["text"]), true)
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			key := strconv.Itoa(index)
			if _, ok := b.indices[key]; !ok {
				b.fail("missing function call item")
				return
			}
			if raw["type"] == "response.function_call_arguments.delta" {
				b.add(key, "", "", asString(raw["delta"]), false)
			} else {
				b.add(key, "", "", asString(raw["arguments"]), true)
			}
		case "response.output_item.added", "response.output_item.done":
			b.responseItem(index, asMap(raw["item"]))
		case "response.completed", "response.incomplete":
			resp = asMap(raw["response"])
			b.completed = true
		default:
			return
		}
		if !b.completed {
			return
		}
	}
	if resp["status"] == "incomplete" || raw["type"] == "response.incomplete" {
		b.stop = asString(asMap(resp["incomplete_details"])["reason"])
		if b.stop != "max_output_tokens" && b.stop != "content_filter" {
			b.fail("incomplete Responses output")
		}
	}
	for i, v := range asSlice(resp["output"]) {
		b.responseItem(i, asMap(v))
	}
}
