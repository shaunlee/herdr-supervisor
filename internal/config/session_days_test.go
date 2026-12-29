package config

import (
	"strings"
	"testing"
)

func TestSessionKeepDays(t *testing.T) {
	c := Default(t.TempDir())
	if c.Timing.SessionKeepDays != 7 {
		t.Errorf("default %d, want 7", c.Timing.SessionKeepDays)
	}
	c.Timing.SessionKeepDays = -1
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "session_keep_days") {
		t.Errorf("negative accepted: %v", err)
	}
}
