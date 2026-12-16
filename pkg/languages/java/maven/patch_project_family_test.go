package maven

import (
	"testing"
)

// TestPatchProject_PropertyDowngradeHoldsFamilyBack calls the exported
// PatchProject directly, without Maven.Update. A downgraded property read by
// jackson-databind must hold back the undeclared jackson-core in the same
// family, so jackson-core is not added at the older version.
func TestPatchProject_PropertyDowngradeHoldsFamilyBack(t *testing.T) {
	dir := copyTomeePom(t)
	project := parsePomIn(t, dir)
	patches := []Patch{
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-databind", Version: "2.21.7"},
		{GroupID: "com.fasterxml.jackson.core", ArtifactID: "jackson-core", Version: "2.21.7"},
	}

	out, err := PatchProject(t.Context(), project, patches, map[string]string{"version.jackson": "2.21.7"})
	if err != nil {
		t.Fatalf("PatchProject() error = %v", err)
	}
	if got, ok := managedVersion(out, "com.fasterxml.jackson.core:jackson-core"); ok && got == "2.21.7" {
		t.Errorf("jackson-core was added at 2.21.7 although its family was held back")
	}
	if got := out.Properties.Entries["version.jackson"]; got != "2.22.4" {
		t.Errorf("version.jackson = %q, want the upstream value 2.22.4", got)
	}
}
