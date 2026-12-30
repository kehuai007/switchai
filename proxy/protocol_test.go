package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"switchai/config"
	"switchai/history"
	"switchai/stats"
)

const legacyMessages = "legacy-messages"
const responsesPath = "/v1/responses"
const rImages = `{"model":"alias-fb","instructions":"role","max_output_tokens":48,"input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_image","image_url":"data:image/png;base64,` + pngFixture + `"},{"type":"input_image","image_url":"` + urlFixture + `"}]}]}`
const rOK = `{"id":"resp_a","model":"m2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"yes"}]}],"usage":{"input_tokens":13,"input_tokens_details":{"cached_tokens":9},"output_tokens":2}}`
const aOK = `{"id":"msg_a","model":"m2","content":[{"type":"text","text":"yes"}],"stop_reason":"end_turn","usage":{"input_tokens":4,"cache_read_input_tokens":9,"output_tokens":2}}`
const cOK = `{"model":"m2","choices":[{"message":{"role":"assistant","content":"yes"},"finish_reason":"stop"}],"usage":{"prompt_tokens":13,"prompt_tokens_details":{"cached_tokens":9},"completion_tokens":2}}`
const gOK = `{"modelVersion":"m2","candidates":[{"content":{"parts":[{"text":"yes"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":13,"cachedContentTokenCount":9,"candidatesTokenCount":1,"thoughtsTokenCount":1}}`

func protocolEnv(t *testing.T, first, second string, a, b *fixtureServer) (*config.Config, string) {
	t.Helper()
	cfg, key := setupFallbackEnv(t, &fallbackUpstream{server: a.server}, &fallbackUpstream{server: b.server}, second != "-")
	stats.Init()
	t.Cleanup(stats.Shutdown)
	for id, proto := range map[string]string{"p-primary": first, "p-fallback": second} {
		if proto == "-" {
			continue
		}
		p := cfg.GetProviderByID(id)
		if proto == legacyMessages {
			p.IsOpenAIFormat = false
			p.UpstreamProtocol = ""
		} else {
			p.UpstreamProtocol = proto
		}
		if err := cfg.UpdateProvider(id, *p); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, key
}
func onlyRoute(t *testing.T) *history.RequestRecord {
	t.Helper()
	rows, n := history.GetRecordsSummary(1, 10, history.RecordFilters{})
	if n != 1 || len(rows) != 1 {
		t.Fatal("request counted more than once or missing", n)
	}
	return history.GetRecord(rows[0].ID)
}
func expectParts(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(s, part) {
			t.Errorf("missing %q from %.1200s", part, s)
		}
	}
}

func TestLegacyMessagesResponsesBearer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != msgPath || r.Header.Get("Authorization") != "Bearer primary-key" || r.Header.Get("X-Api-Key") != "" {
			t.Error("expected Messages with the provider's Bearer credential only")
		}
		b, _ := io.ReadAll(r.Body)
		expectParts(t, string(b), `"model":"m"`, `"messages":`, `"role":"user"`, `"ping"`, `"max_tokens":42`)
		if strings.Contains(string(b), `"input":`) {
			t.Error("Responses input leaked to Messages")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, aOK)
	}))
	defer srv.Close()
	a := &fixtureServer{server: srv}
	_, key := protocolEnv(t, legacyMessages, "-", a, a)
	w := sendGatewayRequest(key, responsesPath, `{"model":"alias-fb","input":"ping","max_output_tokens":42}`)
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}
	expectParts(t, w.Body.String(), `"object":"response"`, `"status":"completed"`, `"type":"output_text"`, `"text":"yes"`)
	if r := onlyRoute(t); r.AttemptCount != 1 || r.Route[0].Protocol != "Messages" || r.OutputTokens != 2 {
		t.Fatal(r.Route)
	}
}

func TestProtocolImageFailover(t *testing.T) {
	for _, tc := range []struct{ primary, backup, path, body, reply, wire, proto, images string }{
		{legacyMessages, "responses", responsesPath, rImages, rOK, responsesPath, "Responses", "input_image"},
		{"responses", legacyMessages, responsesPath, rImages, aOK, msgPath, "Messages", "bu"},
		{"responses", "chat", responsesPath, rImages, cOK, chatPath, "Chat", "BU"},
		{"chat", "messages", responsesPath, rImages, aOK, msgPath, "Messages", "bu"},
		{"messages", "responses", msgPath, aFixture, rOK, responsesPath, "Responses", "input_image"},
		{"responses", "gemini", msgPath, aFixture, gOK, "/v1beta/models/m2:generateContent", "Gemini", "inlineData"},
	} {
		t.Run(tc.primary+"-"+tc.backup, func(t *testing.T) {
			a := imageUpstream(t, 400, fixtureError)
			b := imageUpstream(t, 200, tc.reply)
			_, key := protocolEnv(t, tc.primary, tc.backup, a, b)
			w := sendGatewayRequest(key, tc.path, tc.body)
			n, ac := a.capture()
			m, bc := b.capture()
			if n != 1 || m != 1 || w.Code != 200 || bc.path != tc.wire {
				t.Fatalf("attempts %d/%d, %s => %s: %d %.200s", n, m, ac.path, bc.path, w.Code, w.Body)
			}
			for _, body := range []string{ac.body, bc.body} {
				expectParts(t, body, pngFixture, urlFixture)
				if strings.Index(body, pngFixture) > strings.Index(body, urlFixture) {
					t.Fatal("image order reversed")
				}
			}
			if len(tc.images) == 2 {
				if capturedImages(bc.body) != tc.images {
					t.Fatal(bc.body)
				}
			} else {
				expectParts(t, bc.body, tc.images)
			}
			if tc.path == responsesPath {
				expectParts(t, w.Body.String(), `"type":"output_text"`, `"text":"yes"`, `"cached_tokens":9`, `"input_tokens":13`)
			} else {
				expectParts(t, w.Body.String(), `"type":"message"`, `"text":"yes"`, `"cache_read_input_tokens":9`, `"input_tokens":4`)
			}
			r := onlyRoute(t)
			if r.InputTokens != 4 || r.CacheReadTokens != 9 || r.OutputTokens != 2 || len(r.Route) != 2 || r.Route[1].Protocol != tc.proto || r.Route[1].Images != 2 || r.Route[0].Reason != "image_unsupported" {
				t.Fatalf("usage/route %d %+v", r.TotalTokens, r.Route)
			}
		})
	}
}

func TestProtocolUnrepresentable(t *testing.T) {
	for _, tc := range []struct{ proto, path, body string }{
		{"chat", responsesPath, `{"previous_response_id":"resp_1","input":"next"}`},
		{"messages", responsesPath, `{"input":[{"type":"item_reference","id":"item"}]}`},
		{"chat", responsesPath, `{"input":"read","tools":[{"type":"web_search"}]}`},
		{"messages", responsesPath, `{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","file_id":"file_123"}]}]}`},
		{"responses", msgPath, `{"tools":[{"type":"web_search_20250305"}],"messages":[]}`},
		{"gemini", msgPath, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"absent","content":"x"}]}]}`},
		{"gemini", responsesPath, `{"input":"read"}`},
		{legacyMessages, responsesPath, `{"previous_response_id":"resp_1","input":"next"}`},
		{"gemini", msgPath + "/count_tokens", `{"messages":[]}`},
		{"responses", msgPath + "/count_tokens", `{"messages":[]}`},
	} {
		t.Run(tc.proto+tc.path, func(t *testing.T) {
			a := imageUpstream(t, 200, rOK)
			_, key := protocolEnv(t, tc.proto, "-", a, a)
			w := sendGatewayRequest(key, tc.path, `{"model":"alias-fb",`+tc.body[1:])
			if n, _ := a.capture(); n != 0 || w.Code != 400 {
				t.Fatalf("sent %d, got %d %s", n, w.Code, w.Body)
			}
		})
	}
}
func TestGeminiAuthAndToolResults(t *testing.T) {
	const req = `{"model":"alias-fb","system":"role","tools":[{"name":"look","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"look","input":{"x":1234567890123456789}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngFixture + `"}}]}]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("x-goog-api-key") != "primary-key" || r.Header.Get("Authorization") != "" || r.URL.RequestURI() != "/v1beta/models/m:generateContent" {
			t.Error("bad auth/path", r.URL)
		}
		expectParts(t, string(b), "systemInstruction", "functionDeclarations", "functionCall", "functionResponse", `"id":"x"`, `"name":"look"`, pngFixture, "1234567890123456789")
		io.WriteString(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"look","id":"y","args":{"x":1}}}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()
	a := &fixtureServer{server: srv}
	_, key := protocolEnv(t, "gemini", "-", a, a)
	w := sendGatewayRequest(key, msgPath+"?beta=true", req)
	expectParts(t, w.Body.String(), `"type":"tool_use"`, `"id":"y"`, `"stop_reason":"tool_use"`, `"input":{"x":1}`)
}

func TestResponsesParallelRoundTrip(t *testing.T) {
	const body = `{"model":"alias-fb","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],"tool_choice":"auto","parallel_tool_calls":true,"input":[{"role":"user","content":"run"},{"type":"function_call","call_id":"a","name":"f","arguments":"{\"n\":1}"},{"type":"function_call","call_id":"b","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"b","output":"two"},{"type":"function_call_output","call_id":"a","output":[{"type":"input_image","image_url":"` + urlFixture + `"}]}]}`
	for proto, reply := range map[string]string{
		"messages": `{"content":[{"type":"tool_use","id":"one","name":"g","input":{"n":1}},{"type":"tool_use","id":"two","name":"h","input":{}}],"stop_reason":"tool_use"}`,
		"chat":     `{"choices":[{"message":{"tool_calls":[{"id":"one","function":{"name":"g","arguments":"{\"n\":1}"}},{"id":"two","function":{"name":"h","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
	} {
		t.Run(proto, func(t *testing.T) {
			a := imageUpstream(t, 200, reply)
			_, key := protocolEnv(t, proto, "-", a, a)
			w := sendGatewayRequest(key, responsesPath, body)
			_, cap := a.capture()
			if proto == "messages" {
				expectParts(t, cap.body, `"tool_use_id":"a"`, `"tool_use_id":"b"`, `"input_schema"`, urlFixture)
			} else {
				expectParts(t, cap.body, `"tool_call_id":"a"`, `"tool_call_id":"b"`, `"tool_calls"`, urlFixture)
			}
			expectParts(t, w.Body.String(), `"call_id":"one"`, `"call_id":"two"`, `"arguments":"{\"n\":1}"`, `"status":"completed"`)
		})
	}
}
func TestResponsesToolResultToVision(t *testing.T) {
	const req = `{"model":"alias-fb","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"look","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"image","source":{"type":"url","url":"` + urlFixture + `"}}]}]}]}`
	a := imageUpstream(t, 200, `{"output":[{"type":"function_call","name":"read","call_id":"c","arguments":"{\"n\":4}"}]}`)
	_, key := protocolEnv(t, "responses", "-", a, a)
	w := sendGatewayRequest(key, msgPath, req)
	_, cap := a.capture()
	expectParts(t, cap.body, `"type":"function_call_output"`, `"type":"input_image"`, `"call_id":"x"`, urlFixture)
	expectParts(t, w.Body.String(), `"type":"tool_use"`, `"id":"c"`, `"input":{"n":4}`, `"stop_reason":"tool_use"`)
}

func TestExplicitCapabilitiesSkip(t *testing.T) {
	for limit, body := range map[string]string{"text_only": rImages, "no_stream": `{"model":"alias-fb","input":"test","stream":true}`, "no_tools": `{"model":"alias-fb","input":"test","tools":[{"type":"function","name":"f"}]}`} {
		t.Run(limit, func(t *testing.T) {
			a := imageUpstream(t, 200, rOK)
			b := imageUpstream(t, 200, rOK)
			cfg, key := protocolEnv(t, "responses", "responses", a, b)
			p := cfg.GetProviderByID("p-primary")
			if err := json.Unmarshal([]byte(fmt.Sprintf(`{"capabilities":{%q:true}}`, limit)), p); err != nil {
				t.Fatal(err)
			}
			if err := cfg.UpdateProvider(p.ID, *p); err != nil {
				t.Fatal(err)
			}
			w := sendGatewayRequest(key, responsesPath, body)
			n, _ := a.capture()
			m, _ := b.capture()
			if n != 0 || m != 1 || w.Code != 200 {
				t.Fatal(n, m, w.Code)
			}
		})
	}
}

func sseEvents(items ...string) string { return "data: " + strings.Join(items, "\n\ndata: ") + "\n\n" }
func TestProtocolStreams(t *testing.T) {
	for _, tc := range []struct {
		proto, path, body, wire, events string
		want                            []string
	}{
		{"chat", responsesPath, rImages, chatPath, sseEvents(
			`{"choices":[{"delta":{"content":"ok"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{"}},{"index":1,"id":"b","function":{"name":"g","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":13,"prompt_tokens_details":{"cached_tokens":9},"completion_tokens":2}}`, "[DONE]"),
			[]string{"response.created", "response.output_text.delta", "response.function_call_arguments.delta", "response.output_item.done", `"call_id":"a"`, `"call_id":"b"`, "response.completed", `"cached_tokens":9`}},
		{"messages", responsesPath, rImages, msgPath, sseEvents(
			`{"type":"message_start","message":{"model":"m","usage":{"input_tokens":4,"cache_read_input_tokens":9}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"f","id":"a","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":2}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`, `{"type":"message_stop"}`),
			[]string{"response.output_item.added", "response.function_call_arguments.done", `"arguments":"{\"x\":2}"`, "response.completed"}},
		{"responses", msgPath, aFixture, responsesPath, sseEvents(
			`{"type":"response.created","response":{"id":"resp_1","model":"m"}}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":"yes"}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","name":"f","call_id":"abc","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"f","call_id":"abc","arguments":"{}"}}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":13,"input_tokens_details":{"cached_tokens":9},"output_tokens":2}}}`),
			[]string{"message_start", "text_delta", "input_json_delta", `"id":"abc"`, "message_stop", `"stop_reason":"tool_use"`}},
		{"gemini", msgPath, aFixture, "/v1beta/models/m:streamGenerateContent?alt=sse", sseEvents(gOK), []string{"message_start", "text_delta", "message_stop", `"stop_reason":"end_turn"`}},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			a := imageUpstream(t, 200, tc.events)
			_, key := protocolEnv(t, tc.proto, "-", a, a)
			w := sendGatewayRequest(key, tc.path, `{"stream":true,`+tc.body[1:])
			_, cap := a.capture()
			if cap.path != tc.wire {
				t.Fatalf("path %s", cap.path)
			}
			expectParts(t, w.Body.String(), tc.want...)
			r := onlyRoute(t)
			if r.StatusCode != 200 || r.InputTokens != 4 || r.CacheReadTokens != 9 || r.OutputTokens != 2 {
				t.Errorf("usage %+v %d", r.Route, r.InputTokens)
			}
		})
	}
}
func TestProtocolStreamErrors(t *testing.T) {
	for _, mode := range []string{"early", "late", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			start := `{"type":"response.created","response":{"id":"resp_1"}}`
			failure := `{"type":"response.failed","response":{"error":{"code":"unsupported_image_input","message":"images are not supported"}}}`
			parts := []string{start}
			if mode != "early" {
				parts = append(parts, `{"type":"response.output_text.delta","delta":"partial"}`)
			}
			if mode != "truncated" {
				parts = append(parts, failure)
			}
			a := imageUpstream(t, 200, sseEvents(parts...))
			b := imageUpstream(t, 200, sseEvents(gOK))
			_, key := protocolEnv(t, "responses", "gemini", a, b)
			w := sendGatewayRequest(key, msgPath, `{"stream":true,`+aFixture[1:])
			n, cap := b.capture()
			if mode == "early" {
				if n != 1 {
					t.Fatal(w.Body)
				}
				expectParts(t, cap.body, pngFixture, urlFixture)
				expectParts(t, w.Body.String(), "message_stop")
			} else {
				if n != 0 || strings.Contains(w.Body.String(), "message_stop") || onlyRoute(t).StatusCode != 502 {
					t.Fatal(n, w.Body)
				}
				expectParts(t, w.Body.String(), "partial", "event: error")
			}
		})
	}
}

func TestGeminiSignedToolContinuation(t *testing.T) {
	a := imageUpstream(t, 200, `{"candidates":[{"content":{"parts":[{"thought":true,"text":"private"},{"thoughtSignature":"opaque","functionCall":{"name":"lookup","args":{"q":"weather"}}}]},"finishReason":"STOP"}]}`)
	_, key := protocolEnv(t, "gemini", "-", a, a)
	w := sendGatewayRequest(key, msgPath, aFixture)
	var reply map[string]any
	if json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(asSlice(reply["content"])) != 1 || strings.Contains(w.Body.String(), "opaque") || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Body)
	}
	id := asString(asMap(asSlice(reply["content"])[0])["id"])
	if id == "" {
		t.Fatal("no tool id")
	}
	body := fmt.Sprintf(`{"model":"alias-fb","messages":[{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"lookup","input":{"q":"weather"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"sunny"}]}]}`, id, id)
	w = sendGatewayRequest(key, msgPath, body)
	n, cap := a.capture()
	if n != 2 || w.Code != 200 {
		t.Fatal(w.Body)
	}
	expectParts(t, cap.body, `"thoughtSignature":"opaque"`, `"name":"lookup"`, "sunny")
}

func TestTranslatedStopsAndFailures(t *testing.T) {
	for _, tc := range []struct {
		proto, path, body, reply, expected string
		status                             int
	}{
		{"chat", responsesPath, rImages, strings.Replace(cOK, `"stop"`, `"length"`, 1), `"status":"incomplete"`, 200},
		{"gemini", msgPath, aFixture, strings.Replace(gOK, "STOP", "MAX_TOKENS", 1), `"stop_reason":"max_tokens"`, 200},
		{"responses", msgPath, aFixture, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`, `"stop_reason":"max_tokens"`, 200},
		{"responses", msgPath, aFixture, `{"output":[{"type":"function_call","call_id":"t","name":"f","arguments":"broken"}]}`, `"type":"error"`, 502},
		{"chat", responsesPath, rImages, `{"invalid":true}`, `"error"`, 502},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			a := imageUpstream(t, 200, tc.reply)
			_, key := protocolEnv(t, tc.proto, "-", a, a)
			w := sendGatewayRequest(key, tc.path, tc.body)
			if w.Code != tc.status || onlyRoute(t).StatusCode != tc.status {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			expectParts(t, w.Body.String(), tc.expected)
		})
	}
}

func TestClaudeInlineSystemWithImage(t *testing.T) {
	const body = `{"model":"alias-fb","system":[{"type":"text","text":"role-A"}],"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + urlFixture + `"}}]},{"role":"system","content":[{"type":"text","text":"role-B"}]}]}`
	for proto, reply := range map[string]string{"gemini": gOK, "responses": rOK, "chat": cOK} {
		t.Run(proto, func(t *testing.T) {
			a := imageUpstream(t, 200, reply)
			_, key := protocolEnv(t, proto, "-", a, a)
			w := sendGatewayRequest(key, msgPath, body)
			_, cap := a.capture()
			if w.Code != 200 {
				t.Fatal(w.Body)
			}
			expectParts(t, cap.body, "role-A", "role-B", urlFixture)
		})
	}
}

func TestCodexNamespace(t *testing.T) {
	const body = `{"model":"alias-fb","input":[{"type":"message","role":"user","content":"read"},{"type":"function_call","namespace":"files","name":"read","arguments":"{}","call_id":"last"},{"type":"function_call_output","call_id":"last","output":"ok"}],"tools":[{"type":"namespace","name":"files","description":"Operations","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]}]}`
	for _, proto := range []string{"chat", "messages"} {
		t.Run(proto, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var data map[string]any
				json.Unmarshal(b, &data)
				if len(asSlice(data["tools"])) != 1 {
					t.Error("missing tool")
					return
				}
				tool := asMap(asSlice(data["tools"])[0])
				if proto == "chat" {
					tool = asMap(tool["function"])
				}
				name := asString(tool["name"])
				if name == "" || strings.Count(string(b), `"name":"`+name+`"`) < 2 {
					t.Error("lost tool history", string(b))
				}
				if proto == "chat" {
					fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"tool","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, name)
				} else {
					fmt.Fprintf(w, `{"content":[{"type":"tool_use","id":"tool","name":%q,"input":{}}],"stop_reason":"tool_use"}`, name)
				}
			}))
			defer srv.Close()
			a := &fixtureServer{server: srv}
			_, key := protocolEnv(t, proto, "-", a, a)
			w := sendGatewayRequest(key, responsesPath, body)
			expectParts(t, w.Body.String(), `"namespace":"files"`, `"name":"read"`, `"call_id":"tool"`)
		})
	}
}

func TestProtocolKeepsFileReferenceForNativeFallback(t *testing.T) {
	a := imageUpstream(t, 200, cOK)
	b := imageUpstream(t, 200, rOK)
	_, key := protocolEnv(t, "chat", "responses", a, b)
	const req = `{"model":"alias-fb","input":[{"type":"function_call","name":"img","arguments":"{}","call_id":"a"},{"type":"function_call_output","call_id":"a","output":[{"type":"input_image","file_id":"file-original"}]}]}`
	w := sendGatewayRequest(key, responsesPath, req)
	n, _ := a.capture()
	m, cap := b.capture()
	if n != 0 || m != 1 || w.Code != 200 || onlyRoute(t).Route[1].Images != 1 {
		t.Fatal(n, m, w.Body)
	}
	expectParts(t, cap.body, "file-original", "function_call_output")
}

func TestLegacyResponsesStreamImageRejection(t *testing.T) {
	const start = `{"type":"message_start","message":{"content":[],"usage":{"input_tokens":11}}}`
	const text = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`
	const reject = `{"type":"error","error":{"message":"This model does not support images"}}`
	for _, phase := range []string{"before-content", "after-content"} {
		t.Run(phase, func(t *testing.T) {
			events := []string{start}
			if phase == "after-content" {
				events = append(events, text)
			}
			a := imageUpstream(t, 200, sseEvents(append(events, reject)...))
			b := imageUpstream(t, 200, sseEvents(
				`{"type":"message_start","message":{"content":[],"usage":{"input_tokens":4}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"seen"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`))
			_, key := protocolEnv(t, legacyMessages, legacyMessages, a, b)
			w := sendGatewayRequest(key, responsesPath, `{"stream":true,`+rImages[1:])
			n, first := a.capture()
			m, last := b.capture()
			rec := onlyRoute(t)
			if n != 1 || capturedImages(first.body) != "bu" || w.Code != 200 {
				t.Fatalf("primary sent %d, HTTP %d, route %+v", n, w.Code, rec.Route)
			}
			if phase == "after-content" {
				if m != 0 || rec.StatusCode != 502 || strings.Contains(w.Body.String(), "response.completed") {
					t.Fatalf("replayed or completed an interrupted stream: %+v", rec.Route)
				}
				expectParts(t, w.Body.String(), "partial", "event: error", `"code":"upstream_error"`)
				return
			}
			if m != 1 || capturedImages(last.body) != "bu" || rec.Route[0].Reason != "image_unsupported" || rec.Route[0].TotalTokens != 11 || rec.TotalTokens != 6 {
				t.Fatalf("unexpected fallback/usage: %d, %+v", rec.TotalTokens, rec.Route)
			}
			expectParts(t, last.body, `"model":"m2"`)
			expectParts(t, w.Body.String(), "seen", "response.completed")
			if strings.Count(w.Body.String(), "event: response.created") != 1 || strings.Contains(w.Body.String(), "event: error") {
				t.Fatal("rejected stream reached the client")
			}
		})
	}
}

func TestMetadataBeforeImageRejection(t *testing.T) {
	a := imageUpstream(t, 200, sseEvents(`{"type":"message_start","message":{"type":"message","content":[],"usage":{"input_tokens":11}}}`, `{"type":"error","error":{"message":"This model does not support images"}}`))
	b := imageUpstream(t, 200, sseEvents(gOK))
	_, key := protocolEnv(t, "messages", "gemini", a, b)
	w := sendGatewayRequest(key, msgPath, `{"stream":true,`+aFixture[1:])
	r := onlyRoute(t)
	if len(r.Route) != 2 || r.Route[0].TotalTokens != 11 || r.TotalTokens != 15 {
		t.Errorf("usage should stay with the attempt: %d %+v", r.TotalTokens, r.Route)
	}
	if n, req := b.capture(); n != 1 || !strings.Contains(req.body, pngFixture) || !strings.Contains(req.body, urlFixture) || strings.Count(w.Body.String(), "event: message_start") != 1 {
		t.Fatal(n, w.Body)
	}
}
func TestGeminiRedirectRemainsLocal(t *testing.T) {
	b := imageUpstream(t, 200, gOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, b.server.URL, 307) }))
	defer srv.Close()
	_, key := protocolEnv(t, "gemini", "-", &fixtureServer{server: srv}, b)
	w := sendGatewayRequest(key, msgPath, aFixture)
	if n, _ := b.capture(); n != 0 || w.Code == 200 {
		t.Error("unexpected request to redirected endpoint", n, w.Code)
	}
}
