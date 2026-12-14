package config

import (
	"strings"
	"testing"
)

// gateway-paths: "The old setting".
func TestARemovedSettingStopsTheStart(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatalf("nothing removed is set: %v", err)
	}
	t.Setenv("AGENT_PI_URL", "http://agent-pi:9800/agent")
	err := Check()
	if err == nil || !strings.Contains(err.Error(), "AGENT_PI_URL") || !strings.Contains(err.Error(), "AGENT_URLS") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenamedSettingsAreRead(t *testing.T) {
	t.Setenv("AGENT_URL", "http://ai-gateway-agent:18090/agent")
	t.Setenv("AGENT_PROFILE", "call")
	t.Setenv("AGENT_WHEN_BUSY", "steer")
	t.Setenv("AGENT_SPEAK_PROGRESS", "false")
	cfg := Load()
	if cfg.AgentURL != "http://ai-gateway-agent:18090/agent" || cfg.AgentProfile != "call" || cfg.AgentWhenBusy != "steer" || cfg.AgentSpeakProgress {
		t.Fatalf("%+v", cfg)
	}
}
