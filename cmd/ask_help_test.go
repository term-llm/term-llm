package cmd

import (
	"strings"
	"testing"
)

func TestAskHelpDescribesProgressiveStopDefaults(t *testing.T) {
	usage := askCmd.Flags().Lookup("stop-when").Usage
	if !strings.Contains(usage, "defaults to timeout with a positive --timeout, done otherwise") {
		t.Fatalf("--stop-when help does not describe both defaults: %s", usage)
	}
}
