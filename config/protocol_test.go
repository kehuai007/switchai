package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUpstreamProtocolReload(t *testing.T) {
	defer setupTestDB(t)()
	c := &Config{}
	for _, src := range []string{
		`{"id":"old","base_url":"https://bridge.test","is_openai_format":true,"preferred_api":"responses"}`,
		`{"id":"new","base_url":"https://bridge.test","upstream_protocol":"responses","capabilities":{"text_only":true,"no_tools":true,"no_stream":true}}`,
		`{"id":"google","base_url":"https://bridge.test/prefix","model":"g;h","upstream_protocol":"gemini"}`,
	} {
		var p Provider
		if err := json.Unmarshal([]byte(src), &p); err != nil {
			t.Fatal(err)
		}
		if err := c.AddProvider(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Load(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"old": "/v1/chat/completions", "new": "/v1/responses", "google": "/prefix/v1beta/models/g:generateContent"} {
		p := c.GetProviderByID(id)
		if got := p.ChatEndpointURL(); got != "https://bridge.test"+want {
			t.Errorf("%s: %s", id, got)
		}
	}
	b, _ := json.Marshal(c.GetProviderByID("new"))
	for _, s := range []string{`"text_only":true`, `"no_tools":true`, `"no_stream":true`, `"is_openai_format":true`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("lost %s", s)
		}
	}
	var bad Provider
	json.Unmarshal([]byte(`{"id":"bad","upstream_protocol":"typo"}`), &bad)
	if c.AddProvider(bad) == nil {
		t.Error("unknown protocol accepted")
	}
}
