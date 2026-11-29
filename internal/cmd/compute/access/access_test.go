package access

import (
	"strings"
	"testing"
)

func TestRequestHelpDoesNotPromiseManualApproval(t *testing.T) {
	cmd := requestCommand()
	texts := []string{cmd.Long}
	for _, name := range []string{"wait", "message"} {
		texts = append(texts, cmd.Flags().Lookup(name).Usage)
	}
	for _, text := range texts {
		if strings.Contains(strings.ToLower(text), "manual") {
			t.Errorf("help says approval is manual: %q", text)
		}
	}
	if !strings.Contains(cmd.Long, "self-service") {
		t.Errorf("help does not describe self-service access: %q", cmd.Long)
	}
}
