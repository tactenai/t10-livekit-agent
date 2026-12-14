package engine

import (
	"errors"
	"fmt"
	"testing"

	"t10-livekit-agent/internal/provider"
)

// gateway-paths: a pool without voice is heard as no agent, not a failure to retry.
func TestFailureSpeechSaysNoAgentCanTakeTheCall(t *testing.T) {
	convo := &Conversation{}
	noAgent := fmt.Errorf("%w: no pool takes calls", provider.ErrNoAgent)
	if got := failureSpeech(convo, noAgent); got != "Sorry, no agent can take this call." {
		t.Errorf("no agent: %q", got)
	}
	if got := failureSpeech(convo, errors.New("timeout")); got != "Sorry, I can't answer that right now. Please try again." {
		t.Errorf("other: %q", got)
	}
	convo.Append("user", "你好")
	if got := failureSpeech(convo, noAgent); got != "抱歉，现在没有可以接听电话的助手。" {
		t.Errorf("in Chinese: %q", got)
	}
}
