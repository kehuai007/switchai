package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"switchai/config"
	"testing"
)

func setProfile(t *testing.T, cfg *config.Config, id, name, value string) {
	t.Helper()
	p := cfg.GetProviderByID(id)
	if err := json.Unmarshal([]byte(`{"models":{"`+name+`":`+value+`}}`), &p.Capabilities); err != nil {
		t.Fatal(err)
	}
	if err := cfg.UpdateProvider(id, *p); err != nil {
		t.Fatal(err)
	}
}
func TestPerModelRouting(t *testing.T) {
	const text = `{"input_modalities":["text"],"output_modalities":["text"],"context_window":4,"max_input_tokens":1,"max_output_tokens":2}`
	const vision = `{"input_modalities":["text","image"],"output_modalities":["text","audio"]}`
	const requested = `{"model":"alias-fb","input":"a prompt longer than the declared window","max_output_tokens":98765}`
	for _, tc := range []struct{ name, body, reason string }{
		{"input", rImages, "input_modality"},
		{"tool", codexHistory, "input_modality"},
		{"output", `{"model":"alias-fb","input":"hi","modalities":["text","audio"]}`, "output_modality"},
		{"video", `{"model":"alias-fb","input":[{"role":"user","content":[{"type":"input_video","video_url":"clip"}]}]}`, "input_modality"},
		{"limits", requested, "success"},
		{"sibling", rImages, "success"},
		{"direct", rImages, "image_route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, backup := imageUpstream(t, 200, rOK), imageUpstream(t, 200, rOK)
			cfg, key := protocolEnv(t, "responses", "responses", primary, backup)
			model := "m"
			if tc.name == "sibling" {
				model = "sibling"
			}
			setProfile(t, cfg, "p-primary", model, text)
			if tc.name != "video" {
				setProfile(t, cfg, "p-fallback", "m2", vision)
			}
			if tc.name == "direct" {
				id := findKeyIDByKey(cfg, key)
				m := cfg.LoadMappingsForKey(id)[0]
				m.FallbackOnImage = true
				if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
					t.Fatal(err)
				}
			}
			w := sendGatewayRequest(key, responsesPath, tc.body)
			n, a := primary.capture()
			b, second := backup.capture()
			r := onlyRoute(t)
			if w.Code != 200 || n+b != 1 || len(r.Route) == 0 || r.Route[0].Reason != tc.reason || (tc.reason == "success") != (n == 1) {
				t.Fatalf("status=%d calls=%d+%d route=%+v", w.Code, n, b, r.Route)
			}
			if tc.name == "limits" {
				expectParts(t, a.body, `"max_output_tokens":98765`, "a prompt longer than the declared window")
			}
			if b == 1 && (tc.body == rImages || tc.body == codexHistory) {
				expectParts(t, second.body, pngFixture, urlFixture)
			}
		})
	}
}
func TestAliasProfilesWithoutUpstreamNames(t *testing.T) {
	a := imageUpstream(t, 200, rOK)
	cfg, key := protocolEnv(t, "responses", "responses", a, a)
	setProfile(t, cfg, "p-primary", "m", `{"input_modalities":["text"],"output_modalities":["text"],"context_window":1048576,"max_input_tokens":131072,"max_output_tokens":32768}`)
	setProfile(t, cfg, "p-fallback", "m2", `{"input_modalities":["image","text","audio"],"output_modalities":["text","audio"]}`)
	id := findKeyIDByKey(cfg, key)
	m := cfg.LoadMappingsForKey(id)[0]
	m.FallbackOnImage = true
	if err := cfg.UpdateMapping(id, m.ID, m); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.AddMapping(id, config.ModelMapping{UserModel: "untouched", ProviderModel: "private-sibling", ProviderID: "p-primary"}); err != nil {
		t.Fatal(err)
	}
	for _, anthropic := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		if anthropic {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		w := httptest.NewRecorder()
		newTestEngine().ServeHTTP(w, req)
		var resp struct{ Data []map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Data) != 2 {
			t.Fatal(w.Body)
		}
		row := resp.Data[0]
		if row["id"] != "alias-fb" || row["context_window"] != float64(1048576) || row["max_input_tokens"] != float64(131072) || row["max_output_tokens"] != float64(32768) || resp.Data[1]["context_window"] != nil || strings.Contains(w.Body.String(), "private-sibling") {
			t.Fatalf("metadata missing or exposed: %s", w.Body)
		}
		expectParts(t, w.Body.String(), `"input_modalities":["text","image","audio"]`, `"output_modalities":["text","audio"]`)
	}
}

func TestRestrictionsFollowActualProviderModel(t *testing.T) {
	for _, tc := range []struct{ rule, request, reason string }{
		{"no_tools", `{"model":"alias-fb","input":"hi","tools":[{"type":"function","name":"read"}]}`, "no_tools"},
		{"no_stream", `{"model":"alias-fb","input":"hi","stream":true}`, "no_stream"},
		{"text_only", rImages, "text_only"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			a := imageUpstream(t, 200, rOK)
			cfg, key := protocolEnv(t, "responses", "responses", a, a)
			id := findKeyIDByKey(cfg, key)
			mapping := cfg.LoadMappingsForKey(id)[0]
			mapping.FallbackProviderID = "p-primary"
			if err := cfg.UpdateMapping(id, mapping.ID, mapping); err != nil {
				t.Fatal(err)
			}
			setProfile(t, cfg, "p-primary", "m", `{"`+tc.rule+`":true}`)
			if err := cfg.Load(); err != nil {
				t.Fatal(err)
			}
			p := cfg.GetProviderByID("p-primary")
			in, err := parseInput([]byte(tc.request))
			if err != nil {
				t.Fatal(err)
			}
			if r := in.restrictions(p, responsesPath, "m"); r != tc.reason {
				t.Fatalf("missing model restriction %s", r)
			}
			if r := in.restrictions(p, responsesPath, "m2"); r != "" {
				t.Fatalf("restriction leaked to sibling: %s", r)
			}
			if tc.rule == "no_stream" {
				return
			}
			w := sendGatewayRequest(key, responsesPath, tc.request)
			n, msg := a.capture()
			rec := onlyRoute(t)
			if w.Code != 200 || n != 1 || len(rec.Route) != 2 || rec.Route[0].Reason != tc.reason || rec.Route[1].Model != "m2" {
				t.Fatalf("expected one call to sibling, got %d %+v", n, rec.Route)
			}
			if tc.rule == "text_only" {
				expectParts(t, msg.body, pngFixture, urlFixture)
			}
		})
	}
}
