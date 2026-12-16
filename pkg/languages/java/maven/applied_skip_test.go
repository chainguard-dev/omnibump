package maven

import (
	"testing"

	"github.com/chainguard-dev/gopom"
)

// A patch that updates one entry is not reported as skipped because another
// entry for the same artifact is already newer.
func TestApplyPatchesToDeps_AppliedPatchNotReportedSkipped(t *testing.T) {
	deps := []gopom.Dependency{
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.22.0"},
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.20.0"},
	}
	patch := Patch{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.21.7"}
	missing := map[Patch]struct{}{}

	skipped := applyPatchesToDeps(t.Context(), &deps, []Patch{patch}, missing, map[string]string{})

	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none because the patch updated an entry", skipped)
	}
	if deps[1].Version != "2.21.7" {
		t.Errorf("older entry version = %q, want 2.21.7", deps[1].Version)
	}
	if deps[0].Version != "2.22.0" {
		t.Errorf("newer entry version = %q, want it kept at 2.22.0", deps[0].Version)
	}
}
