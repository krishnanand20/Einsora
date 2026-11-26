package config

import (
	"path/filepath"
	"testing"
)

func TestAgentListenerIsOptInAndValidated(t *testing.T) {
	base := map[string]string{"EINSORA_CLUSTER_BACKEND": "agent", "EINSORA_DATABASE_URL": "sqlite:" + filepath.Join(t.TempDir(), "db"), "EINSORA_AGENT_LISTEN_ADDR": "0.0.0.0:8443", "EINSORA_AGENT_URL": "https://lab.example:8443"}
	if _, err := FromEnv(env(base)); err != nil {
		t.Fatal(err)
	}
	for _, change := range []map[string]string{{"EINSORA_AGENT_URL": "http://lab.example"}, {"EINSORA_AGENT_LISTEN_ADDR": ""}, {"EINSORA_CLUSTER_BACKEND": "fake"}, {"EINSORA_DATABASE_URL": ""}, {"EINSORA_AGENT_CA_DIR": "relative"}, {"EINSORA_AGENT_URL": "https://lab.example?token=bad"}} {
		values := map[string]string{}
		for k, v := range base {
			values[k] = v
		}
		for k, v := range change {
			values[k] = v
		}
		if _, err := FromEnv(env(values)); err == nil {
			t.Fatalf("accepted invalid listener settings: %v", change)
		}
	}
	c, err := AgentFromEnv(env(map[string]string{"EINSORA_ENV": "production", "EINSORA_DATABASE_URL": "not-a-database", "EINSORA_MACHINE_OWNER": "not valid", "EINSORA_AGENT_URL": "http://ignored"}))
	if err != nil || c.DatabaseURL != "" || c.Env != "production" {
		t.Fatalf("remote agent depended on control-plane settings: %v", err)
	}
	if _, err = AgentFromEnv(env(map[string]string{"EINSORA_AGENT_DRIVERS": "sim"})); err == nil {
		t.Fatal("production remote agent allowed sim")
	}
}
