package config

import (
	"errors"
	"testing"
)

func TestRouteUpgradeAndLegacyEdits(t *testing.T) {
	defer setupTestDB(t)()
	if _, err := db.Exec("ALTER TABLE model_mappings DROP COLUMN routing_json"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO model_mappings(id,server_key_id,user_model,provider_id,provider_model,fallback_enabled,fallback_on_image,fallback_provider_id,fallback_provider_model,created_at) VALUES ('id','k','alias','a','one',1,1,'b','two','old')"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := initDB(); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &Config{Providers: []Provider{{ID: "a", IsActive: true}, {ID: "b", IsActive: true}, {ID: "c", IsActive: true}}, ServerKeys: []ServerKey{{ID: "k"}}}
	cfg.ServerKeys[0].Mappings = cfg.LoadMappingsForKey("k")
	m, _, err := cfg.GetMappingForRouting("k", "alias")
	if err != nil || m.Routing != nil || !m.FallbackOnImage || m.FallbackProviderModel != "two" {
		t.Fatal(m, err)
	}
	m.Routing = &RoutingPolicy{MaxAttempts: 1, ExtraFallbacks: []FallbackTarget{{ProviderID: "c", Model: "three"}}}
	if err := cfg.UpdateMapping("k", "id", *m); err != nil {
		t.Fatal(err)
	}
	m.Routing.ExtraFallbacks[0].Model = "unsafe"
	q := cfg.GetServerKeys()[0].Mappings[0].Routing
	if q.ExtraFallbacks[0].Model != "three" {
		t.Fatal("aliased input")
	}
	q.ExtraFallbacks[0].Model = "bad"
	if cfg.GetServerKeyByID("k").Mappings[0].Routing.ExtraFallbacks[0].Model != "three" {
		t.Fatal("aliased output")
	}
	m.Routing = nil
	m.UserModel = "changed"
	if err := cfg.UpdateMapping("k", "id", *m); err != nil {
		t.Fatal(err)
	}
	got, _, err := cfg.GetMappingForRouting("k", "changed")
	if err != nil || got.Routing == nil || got.Routing.MaxAttempts != 1 || got.Routing.ExtraFallbacks[0].Model != "three" {
		t.Fatal(got, err)
	}
	if ok, err := cfg.HasMappingsForProvider("c"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	m.Routing = &RoutingPolicy{}
	if err := cfg.UpdateMapping("k", "id", *m); err != nil {
		t.Fatal(err)
	}
	if ok, err := cfg.HasMappingsForProvider("c"); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestRoutingBoundsAndTargets(t *testing.T) {
	c := &Config{Providers: []Provider{{ID: "p", IsActive: true}, {ID: "q", IsActive: true}}}
	original := ModelMapping{ProviderID: "p", ProviderModel: "a", FallbackEnabled: true, FallbackOnImage: true, FallbackProviderID: "p", FallbackProviderModel: "b"}
	for name, p := range map[string]RoutingPolicy{
		"negative": {IdleSeconds: -1}, "timeout": {TotalSeconds: 86401}, "attempts": {MaxAttempts: 7}, "total": {TotalAttempts: 25},
		"too-long": {ExtraFallbacks: make([]FallbackTarget, 8)}, "no-vision": {FirstTextOnly: true}, "no-choice": {FirstDisabled: true},
		"duplicate-primary": {ExtraFallbacks: []FallbackTarget{{ProviderID: "p", Model: "a"}}},
		"duplicate-standby": {ExtraFallbacks: []FallbackTarget{{ProviderID: "p", Model: "b"}}},
		"incomplete":        {ExtraFallbacks: []FallbackTarget{{ProviderID: "q"}}},
		"missing":           {ExtraFallbacks: []FallbackTarget{{ProviderID: "missing", Model: "v"}}},
	} {
		m := original
		m.Routing = &p
		if err := c.preparePolicy(&m, "", ""); !errors.Is(err, ErrInvalidRoute) {
			t.Error(name, err)
		}
	}
	m := original
	m.Routing = &RoutingPolicy{FirstDisabled: true, TotalSeconds: 86400, TotalAttempts: 24, MaxAttempts: 6, ExtraFallbacks: []FallbackTarget{{ProviderID: "q", Model: "a"}}}
	if err := c.preparePolicy(&m, "", ""); err != nil {
		t.Fatal(err)
	}
	m.FallbackEnabled = false
	if len(m.Fallbacks()) != 0 {
		t.Fatal("disabled route should not have any active target")
	}
}
