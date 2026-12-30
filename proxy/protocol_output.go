package proxy

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"switchai/config"
)

// Only new cross-protocol pairs use this decoder. Native traffic and the
// existing Chat↔Messages adapters retain their original wire behaviour.
func newProtocolOutput(p *config.Provider, path, model string, stream bool, names functionNames) *protocolOutput {
	wire := p.Protocol(path)
	responses := path == "/v1/responses"
	if !(responses && wire != config.Responses || path == "/v1/messages" && (wire == config.Gemini || wire == config.Responses)) {
		return nil
	}
	prefix := "msg_"
	if responses {
		prefix = "resp_"
	}
	return &protocolOutput{names: names, wire: wire, responses: responses, stream: stream, model: model, targetModel: model, provider: p.ID,
		id: prefix + uuid.NewString(), created: time.Now().Unix(), indices: map[string]int{}, limit: int(byteLimit("SWITCHAI_MAX_RESPONSE_MIB")), open: -1}
}

type outputPart struct {
	namespace            string
	custom               bool
	input                string
	itemID, name, callID string
	data                 strings.Builder
}
type protocolOutput struct {
	names                                         functionNames
	wire, provider, targetModel, model, id, stop  string
	created                                       int64
	responses, stream, started, completed, failed bool
	in, out, read, write                          int
	bytes, limit, seq, open                       int
	parts                                         []*outputPart
	indices                                       map[string]int
	frames                                        []string
	failure                                       string
}

func (b *protocolOutput) usage() object {
	if b.responses {
		total := b.in + b.read + b.write
		return object{"input_tokens": total, "input_tokens_details": object{"cached_tokens": b.read},
			"output_tokens": b.out, "output_tokens_details": object{"reasoning_tokens": 0}, "total_tokens": total + b.out}
	}
	return object{"input_tokens": b.in, "cache_read_input_tokens": b.read, "cache_creation_input_tokens": b.write, "output_tokens": b.out}
}
func (b *protocolOutput) stopReason() string {
	switch b.stop {
	case "length", "MAX_TOKENS", "max_tokens", "max_output_tokens":
		return "max_tokens"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "content_filter":
		return "refusal"
	}
	for _, p := range b.parts {
		if p.name != "" {
			return "tool_use"
		}
	}
	return "end_turn"
}
func (p *outputPart) textPart(text string) object {
	return object{"type": "output_text", "text": text, "annotations": []any{}}
}
func (p *outputPart) item(status string) object {
	m := object{"id": p.itemID, "status": status}
	if p.name != "" {
		if p.namespace != "" {
			m["namespace"] = p.namespace
		}
		m["call_id"] = p.callID
		m["name"] = p.name
		if p.custom {
			m["type"] = "custom_tool_call"
			m["input"] = p.input
		} else {
			m["type"] = "function_call"
			m["arguments"] = p.data.String()
		}
	} else {
		m["type"] = "message"
		m["role"] = "assistant"
		m["content"] = []any{}
		if status != "in_progress" {
			m["content"] = []any{p.textPart(p.data.String())}
		}
	}
	return m
}
func (b *protocolOutput) envelope(status string, content []any) object {
	if !b.responses {
		msg := object{"id": b.id, "type": "message", "role": "assistant", "model": b.model, "content": content, "stop_reason": nil, "stop_sequence": nil, "usage": b.usage()}
		if status != "in_progress" {
			msg["stop_reason"] = b.stopReason()
		}
		return msg
	}
	resp := object{"id": b.id, "object": "response", "created_at": b.created, "model": b.model, "status": status, "output": content, "error": nil, "incomplete_details": nil, "usage": nil}
	if status != "in_progress" {
		resp["usage"] = b.usage()
	}
	if status == "incomplete" {
		reason := "max_output_tokens"
		if b.stopReason() == "refusal" {
			reason = "content_filter"
		}
		resp["incomplete_details"] = object{"reason": reason}
	}
	return resp
}

func (b *protocolOutput) event(kind string, payload object) {
	if b.responses {
		payload["sequence_number"] = b.seq
		b.seq++
	}
	payload["type"] = kind
	b.frames = append(b.frames, anthropicSSEFrame(kind, payload))
}
func (b *protocolOutput) start() {
	if b.started {
		return
	}
	b.started = true
	init := b.envelope("in_progress", []any{})
	if b.responses {
		b.event("response.created", object{"response": init})
		b.event("response.in_progress", object{"response": init})
	} else {
		b.event("message_start", object{"message": init})
	}
}
func (b *protocolOutput) closeBlock() {
	if b.open >= 0 {
		b.event("content_block_stop", object{"index": b.open})
		b.open = -1
	}
}
func (b *protocolOutput) beginPart(i int, p *outputPart) {
	b.start()
	if b.responses {
		b.event("response.output_item.added", object{"output_index": i, "item": p.item("in_progress")})
		if p.name == "" {
			b.event("response.content_part.added", object{"item_id": p.itemID, "output_index": i, "content_index": 0, "part": p.textPart("")})
		}
		return
	}
	b.closeBlock()
	block := object{"type": "text", "text": ""}
	if p.name != "" {
		block = object{"type": "tool_use", "id": p.callID, "name": p.name, "input": object{}}
	}
	b.event("content_block_start", object{"index": i, "content_block": block})
	b.open = i
}
func (b *protocolOutput) delta(i int, p *outputPart, s string) {
	if b.responses {
		data := object{"item_id": p.itemID, "output_index": i, "delta": s}
		if p.name != "" {
			b.event("response.function_call_arguments.delta", data)
		} else {
			data["content_index"] = 0
			b.event("response.output_text.delta", data)
		}
		return
	}
	if b.open != i {
		b.fail("interleaved upstream content blocks")
		return
	}
	d := object{"type": "text_delta", "text": s}
	if p.name != "" {
		d = object{"type": "input_json_delta", "partial_json": s}
	}
	b.event("content_block_delta", object{"index": i, "delta": d})
}

// Both Responses and some bridges repeat full content after the deltas.
// Reconcile by index so a completion snapshot cannot execute a tool twice.
func (b *protocolOutput) add(key, name, id, s string, full bool) {
	if b.failed {
		return
	}
	fn := b.names[name]
	if fn.namespace != "" {
		name = fn.name
	}
	i, exists := b.indices[key]
	if !exists {
		if len(b.parts) >= 4096 || (name == "" && id != "") || (name != "" && id == "") {
			b.fail("invalid upstream content or tool identity")
			return
		}
		prefix := "msg_"
		if fn.custom {
			prefix = "ctc_"
		} else if name != "" {
			prefix = "fc_"
		}
		p := &outputPart{custom: fn.custom, namespace: fn.namespace, itemID: prefix + uuid.NewString(), name: name, callID: id}
		i = len(b.parts)
		b.indices[key] = i
		b.parts = append(b.parts, p)
		b.bytes += len(name) + len(id)
		if b.stream {
			b.beginPart(i, p)
		}
	}
	p := b.parts[i]
	if name != "" && (name != p.name || fn.namespace != p.namespace || fn.custom != p.custom) || id != "" && id != p.callID {
		b.fail("inconsistent function call identity")
		return
	}
	if full {
		var ok bool
		s, ok = strings.CutPrefix(s, p.data.String())
		if !ok {
			b.fail("inconsistent upstream snapshot")
			return
		}
	}
	if s == "" {
		return
	}
	b.bytes += len(s)
	if b.bytes > b.limit {
		b.fail("translated output exceeds configured size")
		return
	}
	p.data.WriteString(s)
	// Custom arguments are JSON fragments. Only emit their text after the
	// entire input string has been decoded and validated in finish().
	if b.stream && !p.custom {
		b.delta(i, p, s)
	}
}
func (b *protocolOutput) fail(message string) {
	b.failed = true
	if b.failure == "" {
		b.failure = message
	}
}
func (b *protocolOutput) errorBody() object {
	message := b.failure
	if message == "" {
		message = "upstream stream incomplete or event too large"
	}
	if b.responses {
		return object{"error": object{"type": "server_error", "code": "upstream_error", "message": message}}
	}
	return object{"type": "error", "error": object{"type": "api_error", "message": message}}
}
func (b *protocolOutput) errorFrame() string {
	data := b.errorBody()
	if b.responses {
		data = asMap(data["error"])
		data["type"] = "error"
		data["sequence_number"] = b.seq
	}
	return anthropicSSEFrame("error", data)
}
func (b *protocolOutput) takeFrames() []string { f := b.frames; b.frames = nil; return f }

func (b *protocolOutput) finish() (object, error) {
	reason := b.stopReason()
	status := "completed"
	if reason == "max_tokens" || reason == "refusal" {
		status = "incomplete"
	}
	if len(b.parts) == 0 && status == "completed" {
		b.fail("upstream returned no supported content")
	}
	content := make([]any, 0, len(b.parts))
	for _, p := range b.parts {
		var args object
		if p.name != "" {
			if p.data.Len() == 0 {
				p.data.WriteString("{}")
			}
			if decodeJSON([]byte(p.data.String()), &args) != nil || args == nil {
				b.fail("invalid upstream tool arguments")
			}
			if p.custom {
				value, ok := args["input"].(string)
				if !ok || len(args) != 1 {
					b.fail("invalid upstream custom tool input")
				}
				p.input = value
			}
		}
		if b.responses {
			content = append(content, p.item(status))
		} else if p.name != "" {
			content = append(content, object{"type": "tool_use", "name": p.name, "id": p.callID, "input": args})
		} else {
			content = append(content, object{"type": "text", "text": p.data.String()})
		}
	}
	if b.failed {
		return b.errorBody(), errors.New(b.failure)
	}
	result := b.envelope(status, content)
	if !b.stream {
		return result, nil
	}
	b.start()
	if b.responses {
		for i, p := range b.parts {
			if p.custom {
				b.event("response.custom_tool_call_input.delta", object{"item_id": p.itemID, "output_index": i, "delta": p.input})
				b.event("response.custom_tool_call_input.done", object{"item_id": p.itemID, "output_index": i, "input": p.input})
			} else if p.name != "" {
				data := object{"item_id": p.itemID, "output_index": i, "name": p.name, "arguments": p.data.String()}
				if p.namespace != "" {
					data["namespace"] = p.namespace
				}
				b.event("response.function_call_arguments.done", data)
			} else {
				b.event("response.output_text.done", object{"item_id": p.itemID, "output_index": i, "content_index": 0, "text": p.data.String()})
				b.event("response.content_part.done", object{"item_id": p.itemID, "output_index": i, "content_index": 0, "part": p.textPart(p.data.String())})
			}
			b.event("response.output_item.done", object{"output_index": i, "item": content[i]})
		}
		b.event("response."+status, object{"response": result})
	} else {
		b.closeBlock()
		b.event("message_delta", object{"delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": b.usage()})
		b.event("message_stop", object{})
	}
	return result, nil
}

func (b *protocolOutput) translate(body []byte, status int) ([]byte, int) {
	var raw object
	if decodeJSON(body, &raw) != nil || raw == nil {
		b.fail("invalid upstream response")
	}
	if status/100 != 2 {
		b.upstreamError(raw)
	} else if !b.failed {
		b.feed(raw)
	}
	result, err := b.finish()
	if err != nil && status < 400 {
		status = 502
	}
	data, _ := json.Marshal(result)
	return data, status
}
