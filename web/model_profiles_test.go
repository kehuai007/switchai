package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"switchai/config"
	"switchai/history"
)

func TestModelProfilesReloadPreviewAndTemplates(t *testing.T) {
	call := protocolAPI(t)
	if err := history.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(history.Shutdown)
	cfg := config.GetConfig()
	const profile = `{"input_modalities":["text"],"output_modalities":["text","audio"],"context_window":1048576,"max_input_tokens":128000,"max_output_tokens":32768}`
	raw := `{"model":"x;y","name":"demo","base_url":"https://demo.test","api_key":"local-private","capabilities":{"no_tools":true,"models":{"x":` + profile + `,"y":{"context_window":65536}}}}`
	result := call("POST", "providers", raw)
	if result.Code != 200 {
		t.Fatal(result.Body)
	}
	p := cfg.ProvidersSnapshot()[0]
	key, err := cfg.GenerateServerKey()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := cfg.ValidateServerKey(key)
	if _, err := cfg.AddMapping(id, config.ModelMapping{UserModel: "alias", ProviderID: p.ID, ProviderModel: "x", FallbackEnabled: true, FallbackProviderID: p.ID, FallbackProviderModel: "y", FallbackOnImage: true}); err != nil {
		t.Fatal(err)
	}
	// Older management pages only send the three legacy switches.
	if w := call("PUT", "providers/"+p.ID, `{"name":"edited","capabilities":{"no_stream":true}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	var preview struct {
		Routes []struct {
			Skip     bool            `json:"skip_images"`
			Profile  json.RawMessage `json:"capabilities"`
			NoStream bool            `json:"no_stream"`
		}
	}
	path := "server-keys/" + id + "/client-preview?model=alias&client=codex"
	resp := call("GET", path, "")
	if err := json.Unmarshal(resp.Body.Bytes(), &preview); err != nil || len(preview.Routes) != 2 || !preview.Routes[0].Skip || !preview.Routes[0].NoStream || string(preview.Routes[0].Profile) != profile || string(preview.Routes[1].Profile) != `{"context_window":65536}` {
		t.Fatalf("missing model-specific client preview after reload: %s", resp.Body)
	}
	exported := call("GET", "provider-templates", "")
	if !strings.Contains(exported.Body.String(), profile) || strings.Contains(exported.Body.String(), "local-private") {
		t.Fatalf("lost capabilities or leaked secret: %s", exported.Body)
	}
	copy := strings.NewReplacer("edited", "copy", "demo.test", "copy.test").Replace(exported.Body.String())
	if w := call("POST", "provider-templates/import", copy); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := call("PUT", "providers/"+p.ID, `{"capabilities":{"models":{}}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if data := call("GET", "provider-templates", "").Body.String(); strings.Count(data, profile) != 1 {
		t.Errorf("clear original, retain imported copy: %s", data)
	}
}

func TestInvalidModelProfilesDoNotReplaceSavedSettings(t *testing.T) {
	call := protocolAPI(t)
	cfg := config.GetConfig()
	if err := cfg.AddProvider(config.Provider{ID: "p", Name: "old", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"input_modalities":["wrong"]}`, `{"output_modalities":["text","text"]}`,
		`{"max_input_tokens":-1}`, `{"max_output_tokens":1.5}`, `{"context_window":-32768}`,
		`{"context_window":32768,"max_input_tokens":33000}`, `{"context_window":1024,"max_output_tokens":2048}`,
		`{"max_input_tokens":2147483648}`, `{"output_modalities":["file"]}`,
	} {
		payload := fmt.Sprintf(`{"name":"overwritten","capabilities":{"models":{"m":%s}}}`, bad)
		if w := call("PUT", "providers/p", payload); w.Code != 400 {
			t.Errorf("%s: status %d", bad, w.Code)
		}
	}
	if cfg.GetProviderByID("p").Name != "old" {
		t.Error("invalid edit partially applied")
	}
}

func TestPreviewUsesRestrictionsOfEachTarget(t *testing.T) {
	call := protocolAPI(t)
	if err := history.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(history.Shutdown)
	cfg := config.GetConfig()
	w := call("POST", "providers", `{"model":"a;b","name":"two","base_url":"https://example.test","capabilities":{"models":{"a":{"no_tools":true,"text_only":true},"b":{"no_stream":true}}}}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	p := cfg.ProvidersSnapshot()[0]
	key, err := cfg.GenerateServerKey()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := cfg.ValidateServerKey(key)
	if _, err := cfg.AddMapping(id, config.ModelMapping{UserModel: "alias", ProviderID: p.ID, ProviderModel: "a", FallbackEnabled: true, FallbackProviderID: p.ID, FallbackProviderModel: "b"}); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Routes []struct {
			NoTools  bool `json:"no_tools"`
			NoStream bool `json:"no_stream"`
			TextOnly bool `json:"text_only"`
		}
	}
	resp := call("GET", "server-keys/"+id+"/client-preview?model=alias&client=codex", "")
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil || len(out.Routes) != 2 {
		t.Fatal(resp.Body)
	}
	a, b := out.Routes[0], out.Routes[1]
	if !a.NoTools || a.NoStream || !a.TextOnly || b.NoTools || !b.NoStream || b.TextOnly {
		t.Errorf("unexpected restrictions: %+v", out.Routes)
	}
}
