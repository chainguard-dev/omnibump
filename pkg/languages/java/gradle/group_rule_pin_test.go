package gradle

import (
	"testing"

	"github.com/chainguard-dev/omnibump/pkg/languages"
)

// A group-wide resolution rule sets io.netty modules to the netty version but
// excludes netty-tcnative-*. The rule's version is not tcnative's version, so
// no managed pin is written for tcnative, and 4.1.132 is never pinned to it.
func TestGradle_Update_GroupRuleDoesNotPinExcludedModule(t *testing.T) {
	const tcnative = "io.netty:netty-tcnative-boringssl-static"
	dir := copyFixture(t, "kafbat-rule-style")
	cfg := &languages.UpdateConfig{
		RootDir:      dir,
		Dependencies: []languages.Dependency{{Name: tcnative, Version: "2.0.70.Final"}},
	}
	if err := (&Gradle{}).Update(t.Context(), cfg); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got, pinned := managedPins(t, dir)[tcnative]; pinned {
		t.Errorf("%s force-pinned to %q, want no pin", tcnative, got)
	}
}
