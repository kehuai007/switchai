package proxy

import (
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Messages has no field for Gemini's opaque function-call signature. Give
// signed calls a unique tool_use id and keep only the matching metadata in a
// bounded, provider-scoped cache. Never inject a fabricated signature.
type signedCall struct {
	key, provider, model, id, signature string
	expires                             time.Time
}

var geminiCalls struct {
	sync.Mutex
	slots [1024]signedCall
	next  int
}

func geminiToolID(provider, model, id, signature string) (string, error) {
	if signature == "" {
		if id != "" {
			return id, nil
		}
		return "toolu_" + uuid.NewString(), nil
	}
	if len(signature) > 64<<10 || len(id) > 1024 {
		return "", unsupported("oversized Gemini tool metadata")
	}
	key := "toolu_gem_" + uuid.NewString()
	geminiCalls.Lock()
	defer geminiCalls.Unlock()
	geminiCalls.slots[geminiCalls.next] = signedCall{key, provider, model, id, signature, time.Now().Add(time.Hour)}
	geminiCalls.next = (geminiCalls.next + 1) % len(geminiCalls.slots)
	return key, nil
}
func geminiCall(provider, model, key string) (string, string, error) {
	if !strings.HasPrefix(key, "toolu_gem_") {
		return key, "", nil
	}
	geminiCalls.Lock()
	defer geminiCalls.Unlock()
	for i := range geminiCalls.slots {
		call := &geminiCalls.slots[i]
		if call.key == key && call.provider == provider && call.model == model && time.Now().Before(call.expires) {
			return call.id, call.signature, nil
		}
	}
	return "", "", unsupported("missing or expired Gemini tool signature")
}

func geminiImage(b object) (object, error) {
	src := asMap(b["source"])
	switch src["type"] {
	case "base64":
		if asString(src["data"]) != "" && strings.HasPrefix(asString(src["media_type"]), "image/") {
			return object{"inlineData": object{"mimeType": src["media_type"], "data": src["data"]}}, nil
		}
	case "url":
		// Forward the URL as data. SwitchAI must never download a prompt URL.
		if u, err := url.Parse(asString(src["url"])); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" || u.Scheme == "gs") {
			file := object{"fileUri": src["url"]}
			mime := asString(src["media_type"])
			if mime == "" {
				mime = map[string]string{".png": "image/png", ".webp": "image/webp", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif"}[strings.ToLower(path.Ext(u.Path))]
			}
			if mime != "" {
				file["mimeType"] = mime
			}
			return object{"fileData": file}, nil
		}
	}
	return nil, errImageConversion
}

func geminiResult(b object, call object) (object, error) {
	if call == nil {
		return nil, unsupported("tool_result without matching tool_use")
	}
	var texts []string
	var media []any
	for _, v := range claudeBlocks(b["content"]) {
		item := asMap(v)
		switch item["type"] {
		case "text":
			texts = append(texts, asString(item["text"]))
		case "image":
			img, err := geminiImage(item)
			if err != nil {
				return nil, err
			}
			media = append(media, img)
		default:
			return nil, unsupported("tool_result content")
		}
	}
	label := "output"
	if b["is_error"] == true {
		label = "error"
	}
	result := fields(call, "id", "name")
	result["response"] = object{label: strings.Join(texts, "\n")}
	if len(media) > 0 {
		result["parts"] = media
	}
	return object{"functionResponse": result}, nil
}

func toGemini(src object, provider string) (object, error) {
	if err := validateClaudeTools(src); err != nil {
		return nil, err
	}
	req := object{}
	generation := object{}
	for key, target := range map[string]string{"temperature": "temperature", "max_tokens": "maxOutputTokens", "stop_sequences": "stopSequences", "top_p": "topP", "top_k": "topK"} {
		if v := src[key]; v != nil {
			generation[target] = v
		}
	}
	if thought := asMap(src["thinking"]); thought["type"] == "enabled" && thought["budget_tokens"] != nil {
		generation["thinkingConfig"] = object{"thinkingBudget": thought["budget_tokens"]}
	}
	if len(generation) > 0 {
		req["generationConfig"] = generation
	}
	if system := claudeSystemToText(src["system"]); system != "" {
		req["systemInstruction"] = object{"parts": []any{object{"text": system}}}
	}
	var tools []any
	for _, raw := range asSlice(src["tools"]) {
		t := asMap(raw)
		fn := fields(t, "name", "description")
		if schema := t["input_schema"]; schema != nil {
			fn["parametersJsonSchema"] = schema
		}
		tools = append(tools, fn)
	}
	if len(tools) > 0 {
		req["tools"] = []any{object{"functionDeclarations": tools}}
	}
	if choice := asMap(src["tool_choice"]); choice != nil {
		cfg := object{}
		switch choice["type"] {
		case "any":
			cfg["mode"] = "ANY"
		case "tool":
			cfg["mode"] = "ANY"
			cfg["allowedFunctionNames"] = []string{asString(choice["name"])}
		case "auto", "none":
			cfg["mode"] = strings.ToUpper(asString(choice["type"]))
		default:
			return nil, unsupported("tool_choice")
		}
		req["toolConfig"] = object{"functionCallingConfig": cfg}
	}
	pending := map[string]object{}
	var contents []any
	for _, v := range asSlice(src["messages"]) {
		msg := asMap(v)
		role := asString(msg["role"])
		if role == "assistant" {
			role = "model"
		} else if role != "user" {
			return nil, unsupported("message role")
		}
		var parts []any
		for _, raw := range claudeBlocks(msg["content"]) {
			b := asMap(raw)
			var part object
			var err error
			switch b["type"] {
			case "text":
				part = object{"text": b["text"]}
			case "image":
				part, err = geminiImage(b)
			case "tool_use":
				key := asString(b["id"])
				if key == "" || pending[key] != nil || asString(b["name"]) == "" {
					return nil, unsupported("tool_use")
				}
				id, signature, e := geminiCall(provider, asString(src["model"]), key)
				if e != nil {
					return nil, e
				}
				call := object{"name": b["name"], "args": b["input"]}
				if id != "" {
					call["id"] = id
				}
				pending[key] = call
				part = object{"functionCall": call}
				if signature != "" {
					part["thoughtSignature"] = signature
				}
			case "tool_result":
				id := asString(b["tool_use_id"])
				part, err = geminiResult(b, pending[id])
				delete(pending, id)
			default:
				return nil, unsupported("Messages content block")
			}
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			return nil, unsupported("empty Gemini turn")
		}
		contents = append(contents, object{"role": role, "parts": parts})
	}
	if len(pending) > 0 || len(contents) == 0 {
		return nil, unsupported("incomplete Gemini history")
	}
	req["contents"] = contents
	return req, nil
}

func geminiImageCount(body object) int {
	n := 0
	for _, turn := range asSlice(body["contents"]) {
		for _, p := range asSlice(asMap(turn)["parts"]) {
			obj := asMap(p)
			if obj["inlineData"] != nil || obj["fileData"] != nil {
				n++
			}
			n += len(asSlice(asMap(obj["functionResponse"])["parts"]))
		}
	}
	return n
}

func geminiUsage(u object) usageSnapshot {
	in, hasIn := asInt(u["promptTokenCount"])
	cached, _ := asInt(u["cachedContentTokenCount"])
	out, hasOut := asInt(u["candidatesTokenCount"])
	thinking, hasThought := asInt(u["thoughtsTokenCount"])
	return usageSnapshot{inputTokens: max(0, in-cached), cacheReadTokens: min(cached, in), outputTokens: out + thinking, hasInput: hasIn, hasCacheRead: hasIn, hasOutput: hasOut || hasThought}
}
