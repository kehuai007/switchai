package config

import (
	"switchai/appdata"
	"testing"
)

func TestProviderSnapshotAndTransaction(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := appdata.Init(); err != nil {
		t.Fatal(err)
	}
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	defer Shutdown()
	cfg := GetConfig()
	for _, id := range []string{"a", "b", "c"} {
		if err := cfg.AddProvider(Provider{ID: id, Name: id, IsActive: true}); err != nil {
			t.Fatal(err)
		}
	}
	saved := cfg.GetProviderByID("b")
	if err := cfg.DeleteProvider("a"); err != nil {
		t.Fatal(err)
	}
	t.Logf("after deleting a, lookup pointer originally b is %s", saved.ID)
	if saved.ID != "b" {
		t.Fail()
	}
	if _, err := db.Exec("CREATE TRIGGER review_abort BEFORE INSERT ON providers WHEN NEW.id='c' BEGIN SELECT RAISE(ABORT, 'simulated failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.AddProvider(Provider{ID: "d", Name: "d"}); err == nil {
		t.Fatal("expected save error")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM providers WHERE id IN ('b','c')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Logf("save failed: b+c rows in DB=%d, both still in memory=%v", n, cfg.GetProviderByID("c") != nil && cfg.GetProviderByID("b") != nil)
	if n != 2 || cfg.GetProviderByID("d") != nil {
		t.Fail()
	}
}

func TestUpgradeImageFlag(t *testing.T) {
	defer setupTestDB(t)()
	if _, err := db.Exec("ALTER TABLE model_mappings DROP COLUMN fallback_on_image"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO model_mappings (id,server_key_id,user_model,provider_id,provider_model,fallback_enabled,fallback_provider_id,fallback_provider_model,created_at) VALUES('m','k','a','p','x',1,'b','y','now')"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := initDB(); err != nil {
			t.Fatal(err)
		}
		m := new(Config).LoadMappingsForKey("k")
		if len(m) != 1 || m[0].FallbackOnImage || !m[0].FallbackEnabled || m[0].FallbackProviderModel != "y" {
			t.Fatal(m)
		}
	}
}
