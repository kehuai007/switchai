package proxy

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"switchai/config"
)

// Codex may put all tool declarations in a developer input item and mix
// custom text tools with JSON functions in the same namespace.
const codexDecl = `{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"Run a snippet","format":{"type":"grammar","syntax":"lark","definition":"start: SOURCE"}},{"type":"function","name":"wait","parameters":{"type":"object"}}]}]}`
const codexHistory = `{"model":"alias-fb","input":[` + codexDecl + `,{"type":"message","role":"user","content":"look"},{"type":"custom_tool_call","namespace":"functions","name":"exec","call_id":"a","input":"text(\"read\")"},{"type":"custom_tool_call_output","call_id":"a","output":[{"type":"input_text","text":"result"},{"type":"input_image","image_url":"data:image/png;base64,` + pngFixture + `"},{"type":"input_image","image_url":"` + urlFixture + `"}]}]}`

func TestCodexCustomToolImages(t *testing.T) {
	const reply = `{"model":"m2","choices":[{"message":{"tool_calls":[{"id":"b","type":"function","function":{"name":"functions__exec","arguments":"{\"input\":\"line 1\\nline 2\"}"}}]},"finish_reason":"tool_calls"}]}`
	a := imageUpstream(t, 400, fixtureError)
	b := imageUpstream(t, 200, reply)
	_, key := protocolEnv(t, legacyMessages, "chat", a, b)
	w := sendGatewayRequest(key, responsesPath, codexHistory)
	n, first := a.capture()
	m, second := b.capture()
	if n != 1 || m != 1 || w.Code != 200 || capturedImages(first.body) != "bu" || capturedImages(second.body) != "BU" {
		t.Fatalf("requests %d/%d, status %d: %s", n, m, w.Code, w.Body)
	}
	for _, body := range []string{first.body, second.body} {
		expectParts(t, body, "functions__exec", "functions__wait", "start: SOURCE", `"required":["input"]`, "result")
		if strings.Index(body, pngFixture) > strings.Index(body, urlFixture) {
			t.Fatal("image order changed")
		}
	}
	expectParts(t, first.body, `"input":{"input":"text(\"read\")"}`, `"tool_use_id":"a"`)
	expectParts(t, second.body, `"tool_call_id":"a"`, "Tool result a")
	expectParts(t, w.Body.String(), `"type":"custom_tool_call"`, `"namespace":"functions"`, `"name":"exec"`, `"input":"line 1\nline 2"`, `"call_id":"b"`)
	r := onlyRoute(t)
	if r.AttemptCount != 2 || r.SwitchCount != 1 || r.Route[0].Reason != "image_unsupported" || r.Route[1].Images != 2 {
		t.Fatal(r.Route)
	}
}

func TestCodexCustomStream(t *testing.T) {
	const req = `{"model":"alias-fb","stream":true,"tools":[{"type":"function","name":"other"}],"input":[` + codexDecl + `,{"role":"user","content":"run"}]}`
	reply := sseEvents(
		`{"type":"message_start","message":{"content":[]}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"functions__exec","id":"call1","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"inp"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"ut\":\"text(\\\"你好\\\")\"}"}}`,
		`{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`)
	a := imageUpstream(t, 200, reply)
	_, key := protocolEnv(t, legacyMessages, "-", a, a)
	w := sendGatewayRequest(key, responsesPath, req)
	n, out := a.capture()
	if n != 1 || w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	expectParts(t, out.body, `"name":"other"`, `"name":"functions__exec"`)
	data := w.Body.String()
	for _, event := range []string{"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.output_item.done", "response.completed"} {
		if strings.Count(data, "event: "+event+"\n") != 1 {
			t.Fatalf("missing or duplicate %s: %.1400s", event, data)
		}
	}
	expectParts(t, data, `"delta":"text(\"你好\")"`, `"input":"text(\"你好\")"`, `"namespace":"functions"`, `"call_id":"call1"`)
	if strings.Contains(data, "function_call_arguments") {
		t.Fatal("wrapper JSON exposed as a function call")
	}
}

func TestCodexImageRouting(t *testing.T) {
	for _, mode := range []string{"direct", "no-tools", "file", "refusal"} {
		t.Run(mode, func(t *testing.T) {
			a := imageUpstream(t, 400, fixtureError)
			b := imageUpstream(t, 200, rOK)
			cfg, key := protocolEnv(t, legacyMessages, "responses", a, b)
			body := codexHistory
			switch mode {
			case "direct":
				id := findKeyIDByKey(cfg, key)
				mapping := cfg.LoadMappingsForKey(id)[0]
				mapping.FallbackOnImage = true
				if err := cfg.UpdateMapping(id, mapping.ID, mapping); err != nil {
					t.Fatal(err)
				}
			case "no-tools":
				p := cfg.GetProviderByID("p-primary")
				p.Capabilities = config.ProviderCapabilities{NoTools: true}
				if err := cfg.UpdateProvider(p.ID, *p); err != nil {
					t.Fatal(err)
				}
				body = `{"model":"alias-fb","input":[` + codexDecl + `,{"role":"user","content":"read"}]}`
			case "file":
				body = strings.Replace(body, `"image_url":"`+urlFixture+`"`, `"file_id":"file-original"`, 1)
			}
			w := sendGatewayRequest(key, responsesPath, body)
			n, _ := a.capture()
			m, cap := b.capture()
			r := onlyRoute(t)
			reason := map[string]string{"direct": "image_route", "no-tools": "no_tools", "file": "image_conversion", "refusal": "image_unsupported"}[mode]
			expectedSends := 0
			if mode == "refusal" {
				expectedSends = 1
			}
			if n != expectedSends || m != 1 || w.Code != 200 || len(r.Route) != 2 || r.Route[0].Reason != reason {
				t.Fatal(n, m, w.Code, r.Route)
			}
			var want, got object
			if json.Unmarshal([]byte(body), &want) != nil || json.Unmarshal([]byte(cap.body), &got) != nil {
				t.Fatal("invalid request")
			}
			want["model"] = "m2"
			before, _ := json.Marshal(want)
			after, _ := json.Marshal(got)
			if string(before) != string(after) {
				t.Fatal("original Responses payload mutated")
			}
		})
	}
}

func TestCodexOptionalSearch(t *testing.T) {
	const cached = `{"type":"web_search","external_web_access":false}`
	for _, sc := range []string{"cached", "lite", "live", "forced", "native", "other-client"} {
		t.Run(sc, func(t *testing.T) {
			proto, reply := legacyMessages, aOK
			if sc == "native" {
				proto, reply = "responses", rOK
			}
			a := imageUpstream(t, 200, reply)
			_, key := protocolEnv(t, proto, "-", a, a)
			body := `{"model":"alias-fb","input":"ping","tools":[{"type":"function","name":"look"},` + cached + `],"tool_choice":"auto"}`
			if sc == "lite" {
				body = `{"model":"alias-fb","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"look"},` + cached + `]},{"role":"user","content":"ping"}],"tool_choice":"auto"}`
			}
			if sc == "live" {
				body = strings.Replace(body, "false", "true", 1)
			}
			if sc == "forced" {
				body = strings.Replace(body, `"auto"`, `{"type":"web_search"}`, 1)
			}
			req := httptest.NewRequest("POST", responsesPath, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			if sc != "other-client" {
				req.Header.Set("User-Agent", "codex_exec/0.177.3")
			}
			w := httptest.NewRecorder()
			newTestEngine().ServeHTTP(w, req)
			n, got := a.capture()
			switch sc {
			case "cached", "lite":
				if n != 1 || w.Code != 200 || w.Header().Get("X-SwitchAI-Skipped-Tools") != "web_search" || strings.Contains(got.body, "web_search") || !strings.Contains(got.body, "look") {
					t.Fatal(n, w.Code, w.Body)
				}
			case "native":
				if n != 1 || w.Code != 200 || !strings.Contains(got.body, "web_search") || w.Header().Get("X-SwitchAI-Skipped-Tools") != "" {
					t.Fatal(n, w.Code)
				}
			default:
				if n != 0 || w.Code != 400 {
					t.Fatal(n, w.Code)
				}
			}
		})
	}
}

func TestCodexCustomInputValidation(t *testing.T) {
	const req = `{"model":"alias-fb","tools":[{"name":"edit","type":"custom"}],"tool_choice":{"type":"custom","name":"edit"},"input":"hello"}`
	for _, tc := range []struct {
		name, body, reply string
		sent, status      int
	}{
		{"text", req, `{"content":[{"type":"tool_use","id":"x","name":"edit","input":{"input":"hello"}}]}`, 1, 200},
		{"bad-wrapper", req, `{"content":[{"type":"tool_use","id":"x","name":"edit","input":{"input":5}}]}`, 1, 502},
		{"ambiguous", req, `{"content":[{"type":"tool_use","id":"x","name":"edit","input":{"input":"a","other":"b"}}]}`, 1, 502},
		{"wrong-type", strings.Replace(codexHistory, "custom_tool_call_output", "function_call_output", 1), aOK, 0, 400},
		{"wrong-namespace", strings.Replace(codexHistory, `"namespace":"functions"`, `"namespace":"unknown"`, 1), aOK, 0, 400},
		{"not-developer", strings.Replace(codexHistory, `"role":"developer"`, `"role":"user"`, 1), aOK, 0, 400},
		{"conflict", strings.Replace(codexHistory, `"input":[`, `"tools":[{"type":"function","name":"functions__exec"}],"input":[`, 1), aOK, 0, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := imageUpstream(t, 200, tc.reply)
			_, key := protocolEnv(t, legacyMessages, "-", a, a)
			w := sendGatewayRequest(key, responsesPath, tc.body)
			n, got := a.capture()
			if n != tc.sent || w.Code != tc.status {
				t.Fatal(n, w.Code, w.Body)
			}
			if tc.status == 200 {
				expectParts(t, got.body, `"tool_choice":{"name":"edit","type":"tool"}`)
				expectParts(t, w.Body.String(), `"type":"custom_tool_call"`, `"input":"hello"`)
			} else if strings.Contains(w.Body.String(), `"type":"custom_tool_call"`) {
				t.Fatal("invalid tool surfaced to client")
			}
		})
	}
}
