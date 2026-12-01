package transport

import "testing"

func lookup(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestConfigFromLookupReadsSuppliedSettings(t *testing.T) {
	cfg := ConfigFromLookup("gtstudio", lookup(map[string]string{
		EnvBrokerURL: " mqtt://emqx:1883 ",
		EnvUsername:  "server",
		EnvPassword:  "secret",
	}))
	if cfg.URL != "mqtt://emqx:1883" || cfg.Username != "server" || cfg.Password != "secret" {
		t.Fatalf("settings not read through the lookup: %+v", cfg)
	}
	if cfg.ClientID == "" {
		t.Fatal("a client ID must be derived when none is supplied")
	}
}

func TestConfigFromLookupOffWithoutURLOrWhenDisabled(t *testing.T) {
	if cfg := ConfigFromLookup("gtstudio", lookup(nil)); cfg.URL != "" {
		t.Fatalf("no broker URL must leave VDA5050 off: %+v", cfg)
	}
	cfg := ConfigFromLookup("gtstudio", lookup(map[string]string{
		EnvBrokerURL: "mqtt://emqx:1883",
		EnvEnabled:   "false",
	}))
	if cfg.URL != "" {
		t.Fatalf("VDA5050_ENABLED=false must win over a broker URL: %+v", cfg)
	}
}
