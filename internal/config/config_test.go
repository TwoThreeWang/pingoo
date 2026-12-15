package config

import "testing"

func TestLoadSelfHosted(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_EMAIL", "admin@example.com")
	t.Setenv("ADMIN_PASSWORD", "12345678")
	t.Setenv("APP_SECRET", "0123456789abcdef0123456789abcdef")

	t.Setenv("SELF_HOSTED", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.SelfHosted {
		t.Error("SELF_HOSTED unset should default to false")
	}

	t.Setenv("SELF_HOSTED", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with SELF_HOSTED=true error = %v", err)
	}
	if !cfg.SelfHosted {
		t.Error("SELF_HOSTED=true should set SelfHosted = true")
	}
}
