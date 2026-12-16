package maven

import (
	"testing"

	"github.com/chainguard-dev/gopom"
)

// A patch that updates an entry in one dependency list is not reported as
// skipped because an entry in the other list is newer. The two lists are
// walked by separate calls that share the applied set.
func TestApplyPatchesToDeps_AppliedPatchNotReportedSkipped(t *testing.T) {
	dependencies := []gopom.Dependency{
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.22.0"},
	}
	managed := []gopom.Dependency{
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.20.0"},
	}
	patch := Patch{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.21.7"}
	missing := map[Patch]struct{}{}
	applied := make(map[Patch]struct{})

	skipped := applyPatchesToDeps(t.Context(), &dependencies, []Patch{patch}, missing, map[string]string{}, applied)
	skipped = append(skipped, applyPatchesToDeps(t.Context(), &managed, []Patch{patch}, missing, map[string]string{}, applied)...)

	if got := unappliedPatches(skipped, applied); len(got) != 0 {
		t.Errorf("unappliedPatches() = %v, want none because the patch updated an entry", got)
	}
	if managed[0].Version != "2.21.7" {
		t.Errorf("managed entry version = %q, want 2.21.7", managed[0].Version)
	}
	if dependencies[0].Version != "2.22.0" {
		t.Errorf("newer entry version = %q, want it kept at 2.22.0", dependencies[0].Version)
	}
}
