/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package maven implements Maven build tool support for Java projects.
// Ported from pombump with enhancements for the unified omnibump architecture.
package maven

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/gopom"
	"github.com/chainguard-dev/omnibump/pkg/analyzer"
	"github.com/chainguard-dev/omnibump/pkg/languages"
	"github.com/chainguard-dev/omnibump/pkg/languages/java/internal/mavenversion"
	"github.com/chainguard-dev/omnibump/pkg/pathutil"
)

var (
	// versionValidationRegex defines the allowlist for valid version strings.
	// Allows alphanumeric characters, dots, underscores, hyphens, plus signs,
	// commas, and parentheses/brackets for Maven version ranges (e.g. [1.0,2.0)).
	// This prevents injection of quotes, braces, newlines, and other
	// characters that could be used for XML injection in Maven POM files.
	versionValidationRegex = regexp.MustCompile(`^[a-zA-Z0-9._+\-,()\[\]]+$`)

	// ErrInvalidVersion is returned when a version string fails validation.
	ErrInvalidVersion = errors.New("invalid version string")

	// ErrPomNotFound is returned when pom file is not found.
	ErrPomNotFound = errors.New("pom file not found")

	// ErrPropertyValidationFailed is returned when property validation fails.
	ErrPropertyValidationFailed = errors.New("property validation failed")

	// ErrRemoteAnalysisNotImplemented is returned when remote analysis is not implemented.
	ErrRemoteAnalysisNotImplemented = errors.New("remote analysis not yet implemented")

	// ErrMissingRequiredFields is returned when a dependency is missing groupId or artifactId.
	ErrMissingRequiredFields = errors.New("missing required fields for dependency")

	// ErrNotMavenPOM is returned when a file is not a valid Maven POM.
	ErrNotMavenPOM = errors.New("file is not a valid Maven POM")

	// ErrNoPOMsFound is returned when no Maven POM files are found in the project tree.
	ErrNoPOMsFound = errors.New("no Maven POM files found")
)

const (
	// DefaultManifestFile is the conventional Maven POM filename.
	DefaultManifestFile = "pom.xml"

	mavenToolName = "maven"
)

// Maven implements the BuildTool interface for Maven projects.
type Maven struct{}

// mavenXMLNamespacePrefix is the namespace prefix that identifies a Maven POM root element.
// Using a prefix rather than an exact version allows detection of future POM model versions
// (e.g. 4.1.0) without code changes.
const mavenXMLNamespacePrefix = "http://maven.apache.org/POM/"

// IsMavenPom reports whether path is a Maven POM by parsing the XML and checking
// that the root element is <project> with the Maven namespace.
// Returns an error if the file cannot be opened or is not valid XML.
func IsMavenPom(path string) (bool, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return false, fmt.Errorf("cannot open manifest file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	decoder := xml.NewDecoder(f)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("cannot parse manifest file %q: %w", path, err)
		}
		if se, ok := token.(xml.StartElement); ok {
			return se.Name.Local == "project" && strings.HasPrefix(se.Name.Space, mavenXMLNamespacePrefix), nil
		}
	}
}

// Name returns the build tool identifier.
func (m *Maven) Name() string {
	return mavenToolName
}

// Detect checks if a Maven project is present in the directory.
func (m *Maven) Detect(ctx context.Context, dir string) (bool, error) {
	log := clog.FromContext(ctx)

	pomPath := filepath.Join(dir, DefaultManifestFile)
	if ok, err := IsMavenPom(pomPath); err == nil && ok {
		log.Debugf("Detected Maven project at %s", dir)
		return true, nil
	}

	log.Debugf("Scanning %s recursively for Maven POMs", dir)
	if hasMavenPom(dir) {
		log.Debugf("Detected Maven project at %s", dir)
		return true, nil
	}
	log.Debugf("No Maven project detected at %s", dir)
	return false, nil
}

// GetManifestFiles returns Maven manifest files.
func (m *Maven) GetManifestFiles() []string {
	return []string{"pom.xml"}
}

// validateVersion checks if a version string contains only safe characters.
// Returns an error if the version contains characters that could be used for
// XML injection (quotes, braces, newlines, etc.).
func validateVersion(version string) error {
	if !versionValidationRegex.MatchString(version) {
		return fmt.Errorf("%w: %q (allowed characters: a-zA-Z0-9._+-)", ErrInvalidVersion, version)
	}
	return nil
}

// GetAnalyzer returns the Maven analyzer.
func (m *Maven) GetAnalyzer() analyzer.Analyzer {
	return &MavenAnalyzer{}
}

// depDisplayName returns a human-readable identifier for a dependency,
// preferring groupId:artifactId from metadata over the generic Name field.
func depDisplayName(dep languages.Dependency) string {
	if gid, ok := dep.Metadata["groupId"].(string); ok {
		if aid, ok := dep.Metadata["artifactId"].(string); ok {
			return gid + ":" + aid
		}
	}
	if dep.Name != "" {
		return dep.Name
	}
	return "<unknown>"
}

// pomFilePath returns the pom.xml file path to use, honouring ManifestFile when set.
func pomFilePath(cfg *languages.UpdateConfig) string {
	if cfg.ManifestFile != "" {
		return cfg.ManifestFile
	}
	return filepath.Join(cfg.RootDir, "pom.xml")
}

// Update performs dependency updates on a Maven project.
func (m *Maven) Update(ctx context.Context, cfg *languages.UpdateConfig) error {
	clog.InfoContextf(ctx, "Updating Maven project at: %s", cfg.RootDir)
	clog.InfoContextf(ctx, "Dependencies to update: %d", len(cfg.Dependencies))
	clog.InfoContextf(ctx, "Properties to update: %d", len(cfg.Properties))

	// Validate all dependency versions before any file writes (fail-fast).
	// Deps with no version are allowed — they are used to add scope-only entries to
	// DependencyManagement (e.g. scope: provided with no version to suppress a
	// relocated artifact via the Maven exclusion-by-provided-scope trick).
	for _, dep := range cfg.Dependencies {
		if dep.Version == "" {
			clog.InfoContextf(ctx, "Dependency %s has no version: will be written to DependencyManagement without <version>", depDisplayName(dep))
			continue
		}
		if err := validateVersion(dep.Version); err != nil {
			return fmt.Errorf("dependency %s: %w", depDisplayName(dep), err)
		}
	}

	deps := cfg.Dependencies

	// Validate all property values before any file writes (fail-fast)
	for propName, propValue := range cfg.Properties {
		if err := validateVersion(propValue); err != nil {
			return fmt.Errorf("property %s: %w", propName, err)
		}
	}

	// Find pom file
	pomPath := pomFilePath(cfg)
	if _, err := os.Stat(pomPath); os.IsNotExist(err) {
		return fmt.Errorf("%w in: %s", ErrPomNotFound, pomPath)
	}

	// Apply precedence: properties take precedence over direct dependency patches
	// If a dependency uses a property that's being updated, skip the direct patch
	// A property set below the value the POM already has is not a precedence
	// case: its readers keep their patches, so dependencyPropertyUpdates can
	// hold back their family when the property is skipped.
	precedenceProps := make(map[string]string, len(cfg.Properties))
	parsed := map[string]*gopom.Project{}
	for name, value := range cfg.Properties {
		if current, ok := currentPropertyValue(ctx, parsed, pomPath, cfg.RootDir, name); ok && mavenversion.IsDowngrade(current, value) {
			continue
		}
		precedenceProps[name] = value
	}
	var patches []Patch
	var err error
	if len(precedenceProps) > 0 {
		patches, err = applyPrecedenceRules(ctx, pomPath, deps, precedenceProps)
		if err != nil {
			return fmt.Errorf("failed to apply precedence rules: %w", err)
		}
	} else {
		// No properties, convert all dependencies to patches
		patches, err = convertDependenciesToPatches(deps)
		if err != nil {
			return fmt.Errorf("failed to convert dependencies to patches: %w", err)
		}
	}

	// Dependency patches can target versions declared as ${property}. Resolve
	// those first so the property update is sent to the POM that defines it.
	// Patches skipped there as downgrades hold back undeclared members of their
	// family when the root POM is patched below.
	patches, propertyUpdates, skipped, err := dependencyPropertyUpdates(ctx, pomPath, patches, cfg.Properties, cfg.RootDir)
	if err != nil {
		return fmt.Errorf("failed to resolve dependency property updates: %w", err)
	}

	// Resolve each property to the POM file where it is actually defined.
	for propName, propValue := range cfg.Properties {
		if current, ok := currentPropertyValue(ctx, parsed, pomPath, cfg.RootDir, propName); ok && mavenversion.IsDowngrade(current, propValue) {
			clog.WarnContextf(ctx, "Skipping property %s: requested version %s is older than %s already set", propName, propValue, current)
			continue
		}
		propertyPomPath, err := resolvePropertyPomPath(ctx, pomPath, propName, cfg.RootDir)
		if err != nil {
			return fmt.Errorf("failed to resolve file where property %s is set: %w", propName, err)
		}
		propertyUpdates = append(propertyUpdates, pomPropertyUpdate{
			pomFile:       propertyPomPath,
			propertyName:  propName,
			propertyValue: propValue,
		})
	}

	// Group property updates so each POM file is patched once.
	propertiesByPom := make(map[string][]pomPropertyUpdate)
	for _, propertyUpdate := range propertyUpdates {
		propertiesByPom[propertyUpdate.pomFile] = append(propertiesByPom[propertyUpdate.pomFile], propertyUpdate)
	}
	if len(patches) > 0 && propertiesByPom[pomPath] == nil {
		propertiesByPom[pomPath] = nil
	}

	updatedPoms := make(map[string][]byte)
	for updatePomPath, groupedPropertyUpdates := range propertiesByPom {
		var pomPatches, pomSkipped []Patch
		if updatePomPath == pomPath {
			pomPatches = patches
			pomSkipped = skipped
		}
		if err := pathutil.ValidatePathWithinRoot(cfg.RootDir, updatePomPath); err != nil {
			return fmt.Errorf("refusing to update pom file %s: %w", updatePomPath, err)
		}
		// Convert this POM's grouped property updates into patch entries.
		properties := make(map[string]string, len(groupedPropertyUpdates))
		for _, propertyUpdate := range groupedPropertyUpdates {
			properties[propertyUpdate.propertyName] = propertyUpdate.propertyValue
		}
		updatedPom, err := updatePom(ctx, updatePomPath, pomPatches, properties, pomSkipped)
		if err != nil {
			return fmt.Errorf("failed to update pom file %s: %w", updatePomPath, err)
		}
		updatedPoms[updatePomPath] = updatedPom
	}

	if cfg.DryRun {
		clog.InfoContextf(ctx, "Dry run mode: not writing Maven POM changes")
		return nil
	}

	for updatedPomPath, updatedPom := range updatedPoms {
		if err := pathutil.ValidatePathWithinRoot(cfg.RootDir, updatedPomPath); err != nil {
			return fmt.Errorf("refusing to write updated pom file %s: %w", updatedPomPath, err)
		}
		if err := os.WriteFile(updatedPomPath, updatedPom, 0o600); err != nil {
			return fmt.Errorf("failed to write updated pom file %s: %w", updatedPomPath, err)
		}
		clog.InfoContextf(ctx, "Successfully updated %s", updatedPomPath)
	}

	if len(updatedPoms) == 0 {
		clog.InfoContextf(ctx, "No Maven POM changes needed")
	}

	return nil
}

// Validate checks if the updates were applied successfully.
func (m *Maven) Validate(ctx context.Context, cfg *languages.UpdateConfig) error {
	log := clog.FromContext(ctx)

	pomPath := pomFilePath(cfg)

	// Parse the updated POM
	project, err := ParsePom(pomPath)
	if err != nil {
		return fmt.Errorf("failed to parse updated pom file %s: %w", pomPath, err)
	}
	properties := pomProperties(ctx, pomPath, project)

	// Validate dependencies
	for _, dep := range cfg.Dependencies {
		found := false

		// Determine how to match POM dependencies. For Maven coordinates the
		// classifier selector (unset = any variant, "none" = classifier-less,
		// a value = that classifier) decides scope, so reuse depMatchesPatch
		// rather than an exact key compare. searchKey is only for logging.
		var searchKey string
		var matches func(pomDep gopom.Dependency) bool
		if dep.Name != "" {
			searchKey = dep.Name
			matches = func(pomDep gopom.Dependency) bool {
				return depIdentityKey(pomDep.GroupID, pomDep.ArtifactID, pomDep.Classifier) == dep.Name
			}
		} else {
			matchPatch := Patch{
				GroupID:    extractGroupID(dep),
				ArtifactID: extractArtifactID(dep),
				Classifier: extractClassifier(dep),
			}
			searchKey = depIdentityKey(matchPatch.GroupID, matchPatch.ArtifactID, matchPatch.Classifier)
			matches = func(pomDep gopom.Dependency) bool {
				return depMatchesPatch(pomDep, matchPatch)
			}
		}

		// Check in dependencies
		if project.Dependencies != nil {
			for _, pomDep := range *project.Dependencies {
				if matches(pomDep) && mavenversion.AtLeast(resolveVersion(pomDep.Version, properties), dep.Version) {
					found = true
					break
				}
			}
		}

		// Check in dependency management
		if !found && project.DependencyManagement != nil && project.DependencyManagement.Dependencies != nil {
			for _, pomDep := range *project.DependencyManagement.Dependencies {
				if matches(pomDep) && mavenversion.AtLeast(resolveVersion(pomDep.Version, properties), dep.Version) {
					found = true
					break
				}
			}
		}

		if !found {
			log.Warnf("Dependency not found or not at expected version: %s@%s", searchKey, dep.Version)
		}
	}

	// Validate properties. A value newer than expected passes: Update skips a
	// request older than what the POM already sets.
	for propName, expectedValue := range cfg.Properties {
		if properties != nil {
			if actualValue, exists := properties.Entries[propName]; exists {
				if !mavenversion.AtLeast(followProperty(properties.Entries, actualValue), expectedValue) {
					return fmt.Errorf("%w: property %s has value %s, expected %s", ErrPropertyValidationFailed, propName, actualValue, expectedValue)
				}
				continue
			}
		}
		return fmt.Errorf("%w: property %s not found", ErrPropertyNotFound, propName)
	}

	log.Infof("Validation completed successfully")
	return nil
}

// followProperty returns the value a property resolves to within entries,
// following ${...} references. A reference that cannot be followed, or that
// loops, is returned unchanged.
func followProperty(entries map[string]string, value string) string {
	seen := make(map[string]struct{})
	for isPropertyReference(value) {
		name := strings.TrimSuffix(strings.TrimPrefix(value, "${"), "}")
		next, ok := entries[name]
		if _, loop := seen[name]; loop || !ok {
			return value
		}
		seen[name] = struct{}{}
		value = next
	}
	return value
}

// applyPrecedenceRules filters dependencies based on precedence rules:
// - If a dependency uses a property that's being updated, skip the direct patch.
// - Properties take precedence over direct dependency patches.
func applyPrecedenceRules(ctx context.Context, pomPath string, deps []languages.Dependency, properties map[string]string) ([]Patch, error) {
	log := clog.FromContext(ctx)

	// Analyze the POM to understand which dependencies use properties
	analyzer := &MavenAnalyzer{}
	analysis, err := analyzer.Analyze(ctx, pomPath)
	if err != nil {
		return nil, fmt.Errorf("failed to analyze POM for precedence rules: %w", err)
	}

	// Filter dependencies based on property precedence
	var filteredDeps []languages.Dependency
	for _, dep := range deps {
		// Determine the dependency key
		depKey := dep.Name
		if depKey == "" && dep.Metadata != nil {
			if groupID, ok := dep.Metadata["groupId"].(string); ok {
				if artifactID, ok := dep.Metadata["artifactId"].(string); ok {
					depKey = depIdentityKey(groupID, artifactID, extractClassifier(dep))
				}
			}
		}

		// Check if this dependency uses a property
		if depInfo, exists := analysis.Dependencies[depKey]; exists && depInfo.UsesProperty {
			// Check if the property is being updated
			if propertyValue, propertyBeingUpdated := properties[depInfo.PropertyName]; propertyBeingUpdated {
				if dep.Version != "" && propertyValue != dep.Version {
					return nil, fmt.Errorf("%w: dependency %s requests %s but property %s is explicitly set to %s",
						ErrVersionConflict, depKey, dep.Version, depInfo.PropertyName, propertyValue)
				}
				log.Infof("Skipping direct patch for %s (property %s takes precedence)", depKey, depInfo.PropertyName)
				continue // Skip this dependency, property wins
			}
		}

		// Include this dependency in patches
		filteredDeps = append(filteredDeps, dep)
	}

	log.Infof("After precedence filtering: %d patches (skipped %d property-managed)", len(filteredDeps), len(deps)-len(filteredDeps))

	// Convert filtered dependencies to patches
	return convertDependenciesToPatches(filteredDeps)
}

// convertDependenciesToPatches converts unified dependencies to Maven-specific patches.
func convertDependenciesToPatches(deps []languages.Dependency) ([]Patch, error) {
	patches := make([]Patch, 0, len(deps))

	for _, dep := range deps {
		patch := Patch{
			Version: dep.Version,
			Scope:   dep.Scope,
			Type:    dep.Type,
		}

		// Handle different input formats
		if dep.Name != "" {
			// Simple name format (might be groupID:artifactID)
			patch.GroupID = extractGroupID(dep)
			patch.ArtifactID = extractArtifactID(dep)
		} else {
			// Use metadata if available (lowercase 'd' to match Maven XML)
			if groupID, ok := dep.Metadata["groupId"].(string); ok {
				patch.GroupID = groupID
			}
			if artifactID, ok := dep.Metadata["artifactId"].(string); ok {
				patch.ArtifactID = artifactID
			}
		}

		// Classifier (e.g. osx-x86_64) is part of the Maven coordinate identity.
		patch.Classifier = extractClassifier(dep)

		// Set defaults if not specified. These must come from the shared
		// constants: this is the path Update takes, so hardcoding them here
		// previously meant a bare dependency still reached PatchProject as
		// scope=import/type=jar.
		if patch.Scope == "" {
			patch.Scope = defaultScope
		}
		if patch.Type == "" {
			patch.Type = defaultType
		}

		// Validate required fields to prevent malformed XML
		if patch.GroupID == "" || patch.ArtifactID == "" {
			return nil, fmt.Errorf("%w: groupId=%q, artifactId=%q, version=%q (dependency name=%q)",
				ErrMissingRequiredFields, patch.GroupID, patch.ArtifactID, patch.Version, dep.Name)
		}

		patches = append(patches, patch)
	}

	if err := checkClassifierConflicts(patches); err != nil {
		return nil, err
	}

	return patches, nil
}

// checkClassifierConflicts reports an ErrVersionConflict when two patches govern
// an overlapping set of an artifact's classifier variants at different versions.
// A wildcard (unset classifier) overlaps every variant, so it conflicts with any
// other patch for the same groupId:artifactId at a different version. "none" and
// a concrete classifier target disjoint members (the classifier-less dependency
// vs that specific classifier), so they never conflict with each other. Two
// patches at the same version are a harmless overlap and allowed.
func checkClassifierConflicts(patches []Patch) error {
	// Per base coordinate (groupId:artifactId): the version requested by a
	// wildcard patch (empty until one is seen — patches with no version are
	// skipped, so a recorded wildcard is always non-empty), plus the version
	// requested for each concrete member. A member key is the classifier value,
	// or "" for the classifier-less member addressed by "none".
	type base struct {
		wildcard string
		members  map[string]string
	}
	bases := make(map[string]*base, len(patches))

	conflict := func(coord, a, b string) error {
		return fmt.Errorf("%w: dependency %s requests both %s and %s", ErrVersionConflict, coord, a, b)
	}

	for _, p := range patches {
		if p.Version == "" {
			continue
		}
		coord := p.GroupID + ":" + p.ArtifactID
		b := bases[coord]
		if b == nil {
			b = &base{members: make(map[string]string)}
			bases[coord] = b
		}

		// Wildcard and concrete patches alike conflict with a differing wildcard.
		if b.wildcard != "" && b.wildcard != p.Version {
			return conflict(coord, b.wildcard, p.Version)
		}

		if p.Classifier == "" {
			// A wildcard additionally overlaps every concrete member.
			for _, v := range b.members {
				if v != p.Version {
					return conflict(coord, v, p.Version)
				}
			}
			b.wildcard = p.Version
			continue
		}

		memberKey := normalizeClassifier(p.Classifier)
		if v, exists := b.members[memberKey]; exists && v != p.Version {
			return conflict(coord, v, p.Version)
		}
		b.members[memberKey] = p.Version
	}

	return nil
}

// extractGroupID extracts groupID from a dependency.
func extractGroupID(dep languages.Dependency) string {
	// Use lowercase 'd' to match Maven XML naming
	if groupID, ok := dep.Metadata["groupId"].(string); ok {
		return groupID
	}
	// Try to extract from Name if it's in groupID:artifactID format
	if dep.Name != "" {
		parts := splitMavenCoordinate(dep.Name)
		if len(parts) >= 1 {
			return parts[0]
		}
	}
	return ""
}

// extractArtifactID extracts artifactID from a dependency.
func extractArtifactID(dep languages.Dependency) string {
	// Use lowercase 'd' to match Maven XML naming
	if artifactID, ok := dep.Metadata["artifactId"].(string); ok {
		return artifactID
	}
	// Try to extract from Name if it's in groupID:artifactID format
	if dep.Name != "" {
		parts := splitMavenCoordinate(dep.Name)
		if len(parts) >= 2 {
			return parts[1]
		}
	}
	return ""
}

// extractClassifier extracts the Maven <classifier> (e.g. osx-x86_64) from a
// dependency's metadata. Returns "" when none is set.
func extractClassifier(dep languages.Dependency) string {
	if classifier, ok := dep.Metadata["classifier"].(string); ok {
		return classifier
	}
	return ""
}

// splitMavenCoordinate splits a Maven coordinate like "groupID:artifactID" or "groupID:artifactID:version".
func splitMavenCoordinate(coordinate string) []string {
	// Use a simple colon split for Maven coordinates
	var result []string
	for _, part := range coordinate {
		if part == ':' {
			result = append(result, "")
		} else {
			if len(result) == 0 {
				result = append(result, "")
			}
			result[len(result)-1] += string(part)
		}
	}
	return result
}
