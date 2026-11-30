package access

import (
	"strings"
	"testing"
)

func TestRequestHelpDoesNotPromiseManualApproval(t *testing.T) {
	cmd := requestCommand()
	texts := []string{
		cmd.Short,
		cmd.Long,
		cmd.Flags().Lookup("wait").Usage,
		cmd.Flags().Lookup("message").Usage,
	}
	for _, text := range texts {
		lower := strings.ToLower(text)
		for _, claim := range []string{"manual", "someone reviews", "a person reviews", "reviews this by hand"} {
			if strings.Contains(lower, claim) {
				t.Errorf("help says approval is manual (%q): %q", claim, text)
			}
		}
	}
	if !strings.Contains(cmd.Long, "self-service") {
		t.Errorf("help does not describe self-service access: %q", cmd.Long)
	}
}
