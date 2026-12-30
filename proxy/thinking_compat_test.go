package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"switchai/config"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBuildUpstreamRequest_DeepSeekHistoryAvoids400OnEveryTurn(t *testing.T) {
	body := []byte(`{"model":"client-alias","stream":true,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"tools":[{"name":"read","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"native reasoning","signature":"signed"},{"type":"tool_use","id":"native","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"native","content":"native result"}]},{"role":"assistant","content":[{"type":"tool_use","id":"foreign","name":"read","input":{"path":"source.cpp"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"foreign","content":"source contents"}]}]}`)
	original := append([]byte(nil), body...)
	var received [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		received = append(received, raw)
		var request map[string]interface{}
		json.Unmarshal(raw, &request)
		foreign := asSlice(asMap(asSlice(request["messages"])[2])["content"])
		if asString(asMap(foreign[0])["type"]) == "tool_use" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"The content[].thinking in the thinking mode must be passed back to the API."}}`)
			return
		}
		io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
	}))
	defer upstream.Close()
	provider := &config.Provider{ID: "mana", Name: "AI-MANA", BaseURL: upstream.URL}
	for _, requestID := range []string{"turn-one", "turn-two"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
		attempt := doProxyAttempt(c, body, provider, "deepseek-flash", false, requestID)
		if attempt.err != nil {
			t.Fatal(attempt.err)
		}
		attempt.resp.Body.Close()
		if attempt.resp.StatusCode != http.StatusOK || attempt.retryCount != 0 {
			t.Fatalf("%s: status=%d retries=%d; want 200 without a preliminary 400", requestID, attempt.resp.StatusCode, attempt.retryCount)
		}
		if attempt.modifiedRequestBody != string(received[len(received)-1]) {
			t.Fatal("history does not describe the normalized upstream request")
		}
	}
	if len(received) != 2 {
		t.Fatalf("upstream received %d calls for two turns; want 2", len(received))
	}
	if !bytes.Equal(body, original) {
		t.Fatal("client history was mutated")
	}
	for _, raw := range received {
		var request map[string]interface{}
		json.Unmarshal(raw, &request)
		if asString(asMap(request["thinking"])["type"]) != "adaptive" || asString(asMap(request["output_config"])["effort"]) != "max" {
			t.Fatal("thinking mode or effort was changed")
		}
		messages := asSlice(request["messages"])
		native := asSlice(asMap(messages[0])["content"])
		if asString(asMap(native[0])["thinking"]) != "native reasoning" || asString(asMap(native[0])["signature"]) != "signed" || asString(asMap(native[1])["type"]) != "tool_use" {
			t.Fatal("native thinking/tool history was changed")
		}
		for _, fact := range []string{"source.cpp", "source contents", "foreign", "Quoted historical tool call", "Quoted historical tool result"} {
			if !strings.Contains(string(raw), fact) {
				t.Errorf("normalized request lost %q", fact)
			}
		}
	}
}

func TestBuildUpstreamRequest_ThinkingHistoryPreflightScope(t *testing.T) {
	for _, tc := range []struct {
		name, model, thinking    string
		openAI, image, wantQuote bool
	}{
		{name: "enabled", model: "deepseek-flash", thinking: "enabled", wantQuote: true},
		{name: "adaptive", model: "deepseek-v4-pro", thinking: "adaptive", wantQuote: true},
		{name: "disabled", model: "deepseek-flash", thinking: "disabled"},
		{name: "unspecified", model: "deepseek-flash"},
		{name: "other-model", model: "claude-opus-4-8", thinking: "adaptive"},
		{name: "openai-format", model: "deepseek-flash", thinking: "adaptive", openAI: true},
		{name: "image-result", model: "deepseek-flash", thinking: "adaptive", image: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request map[string]interface{}
			json.Unmarshal([]byte(`{"model":"alias","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"result"}]}]}`), &request)
			if tc.thinking != "" {
				request["thinking"] = map[string]interface{}{"type": tc.thinking}
			}
			if tc.image {
				result := asMap(asSlice(asMap(asSlice(request["messages"])[1])["content"])[0])
				result["content"] = []interface{}{map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "base64", "data": "image-bytes"}}}
			}
			body, _ := json.Marshal(request)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			provider := &config.Provider{BaseURL: "http://upstream.test", IsOpenAIFormat: tc.openAI}
			req, prepared, _, err := buildUpstreamRequest(c, body, provider, tc.model, false, "scope-check")
			if err != nil {
				t.Fatal(err)
			}
			req.Body.Close()
			quoted := bytes.Contains(prepared, []byte("Quoted historical tool call"))
			if quoted != tc.wantQuote {
				t.Fatalf("quoted=%v, want %v", quoted, tc.wantQuote)
			}
		})
	}
}

func TestDoRequestWithRetry_ThinkingHistoryKeepsReasoningAndToolFacts(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","thinking":{"type":"enabled"},"output_config":{"effort":"max"},"tools":[{"name":"read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"review this file"},{"role":"assistant","content":[{"type":"text","text":"Reading source"},{"type":"tool_use","id":"foreign-call","name":"read","input":{"path":"source.cpp"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"foreign-call","content":[{"type":"text","text":"int value = 37;"}],"is_error":false}]}]}`)
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		raw, _ := io.ReadAll(r.Body)
		if hits == 1 {
			if !bytes.Equal(raw, body) {
				t.Error("first request must be unchanged")
			}
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"The content[].thinking in the thinking mode must be passed back to the API."}}`)
			return
		}
		var request map[string]interface{}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		if asString(asMap(request["thinking"])["type"]) != "enabled" || asString(asMap(request["output_config"])["effort"]) != "max" {
			t.Error("compat retry changed thinking or effort")
		}
		for _, fact := range []string{"foreign-call", "read", "source.cpp", "int value = 37;", "review this file", "Reading source"} {
			if !strings.Contains(string(raw), fact) {
				t.Errorf("lost fact %q", fact)
			}
		}
		for _, message := range asSlice(request["messages"]) {
			for _, block := range asSlice(asMap(message)["content"]) {
				kind := asString(asMap(block)["type"])
				if kind == "tool_use" || kind == "tool_result" {
					t.Errorf("incompatible historical block remained: %s", kind)
				}
			}
		}
		io.WriteString(w, `{"content":[{"type":"thinking","thinking":"native reasoning","signature":"sig"},{"type":"text","text":"review complete"}]}`)
	}))
	defer upstream.Close()
	request, _ := http.NewRequest(http.MethodPost, upstream.URL, bytes.NewReader(body))
	response, attempt, err := doRequestWithRetry(request, body, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || attempt != 2 || hits != 2 {
		t.Fatalf("status=%d attempts=%d hits=%d; want 200/2/2", response.StatusCode, attempt, hits)
	}
}

func TestDoRequestWithRetry_ThinkingHistoryLeavesUnsupportedOrNativeContent(t *testing.T) {
	cases := map[string]string{
		"native-thinking": `{"tools":[{"name":"read"}],"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"original","signature":"signed"},{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"text"}]}]}`,
		"image-result":    `{"tools":[{"name":"read"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"image","source":{"type":"base64","data":"image-bytes"}}]}]}]}`,
		"missing-result":  `{"tools":[{"name":"read"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":"continue"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			hits := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				raw, _ := io.ReadAll(r.Body)
				if string(raw) != body {
					t.Error("unsupported request changed")
				}
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"The content[].thinking in the thinking mode must be passed back to the API."}}`)
			}))
			defer upstream.Close()
			request, _ := http.NewRequest(http.MethodPost, upstream.URL, strings.NewReader(body))
			response, _, err := doRequestWithRetry(request, []byte(body), nil, 3)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if hits != 1 || response.StatusCode != 400 {
				t.Fatalf("unsupported history retried: hits=%d status=%d", hits, response.StatusCode)
			}
		})
	}
}

func TestThinkingHistoryPreservesNativeTurnsAndExactArguments(t *testing.T) {
	body := []byte(`{"thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"original native reasoning","signature":"signed"},{"type":"tool_use","id":"native","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"native","content":"native result"}]},{"role":"assistant","content":[{"type":"tool_use","id":"one","name":"read","input":{"id":9223372036854775807}},{"type":"tool_use","id":"two","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"two","is_error":true,"content":"file missing"},{"type":"tool_result","tool_use_id":"one","content":"source content"},{"type":"text","text":"continue review"}]}]}`)
	patched, ok := quoteForeignToolHistory(body)
	if !ok {
		t.Fatal("complete parallel tool history was not supported")
	}
	if !bytes.Contains(patched, []byte("9223372036854775807")) {
		t.Fatal("integer argument lost precision")
	}
	var before, after map[string]interface{}
	json.Unmarshal(body, &before)
	json.Unmarshal(patched, &after)
	oldMessages, newMessages := asSlice(before["messages"]), asSlice(after["messages"])
	for _, i := range []int{0, 1} {
		old, _ := json.Marshal(oldMessages[i])
		current, _ := json.Marshal(newMessages[i])
		if !bytes.Equal(old, current) {
			t.Errorf("native message %d changed", i)
		}
	}
	results := asSlice(asMap(newMessages[3])["content"])
	if asString(asMap(results[2])["text"]) != "continue review" {
		t.Error("user text changed")
	}
	if !strings.Contains(asString(asMap(results[0])["text"]), `"is_error":true`) {
		t.Error("tool error flag lost")
	}
}

func TestThinkingHistoryRejectsUnrelatedErrorsAndRetriesOnlyOnce(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"text"}]}]}`)
	for _, tc := range []struct {
		name, response string
		want           int
	}{
		{"unrelated", `{"error":{"message":"invalid tool input"}}`, 1},
		{"thinking-still-rejected", "{\"error\":{\"message\":\"The `content[].thinking` in the thinking mode must be passed back to the API.\"}}", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.WriteHeader(400)
				io.WriteString(w, tc.response)
			}))
			defer upstream.Close()
			req, _ := http.NewRequest(http.MethodPost, upstream.URL, bytes.NewReader(body))
			response, _, err := doRequestWithRetry(req, body, nil, 3)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if hits != tc.want || response.StatusCode != 400 {
				t.Fatalf("hits=%d status=%d", hits, response.StatusCode)
			}
		})
	}
}
