/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package maven

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/gopom"
	"github.com/chainguard-dev/omnibump/pkg/languages/java/internal/mavenversion"
	"github.com/chainguard-dev/omnibump/pkg/pathutil"
	"github.com/ghodss/yaml"
)

var (
	// ErrProjectNil is returned when a POM project is nil.
	ErrProjectNil = errors.New("project is nil")

	// ErrFileTooLarge is returned when a file exceeds size limits.
	ErrFileTooLarge = errors.New("file too large")

	// ErrInvalidDependencyFormat is returned when a dependency string has invalid format.
	ErrInvalidDependencyFormat = errors.New("invalid dependencies format")

	// ErrInvalidPropertyFormat is returned when a property string has invalid format.
	ErrInvalidPropertyFormat = errors.New("invalid properties format")

	// ErrPropertyNotFound is returned when a property patch cannot be applied to
	// the current POM or its local parent POM chain.
	ErrPropertyNotFound = errors.New("property not found")

	// ErrUnsafePomPath is returned when an update would write outside the
	// configured Maven project root. It is an alias for pathutil.ErrUnsafePath.
	ErrUnsafePomPath = pathutil.ErrUnsafePath

	// ErrVersionConflict is returned when two updates try to set different
	// versions for the same dependency or property-backed dependency set.
	ErrVersionConflict = errors.New("conflicting version update detected")
)

// Default scope and type for a dependency. Both are empty so that a patch
// which omits them adds no <scope>/<type> to the POM, leaving Maven to apply
// its own defaults (compile/jar).
//
// These are only ever written when a patch matches nothing and is appended to
// <dependencyManagement> — a matched dependency has only its <version> rewritten
// (see applyPatchesToDeps). Defaulting to scope=import was therefore invalid on
// the one path that uses it: Maven accepts <scope>import</scope> only on
// <type>pom</type>, so an import-scoped jar entry manages the artifact's scope
// to a non-packaged value and silently drops it from the build.
const (
	defaultScope = ""
	defaultType  = ""

	// classifierNone is the sentinel a patch uses to target only the
	// classifier-less variant of an artifact. An unset classifier matches every
	// variant (including classifier-less), so "none" is how an author pins just
	// the plain artifact when classifier'd siblings also exist. It is never
	// written to the POM — it normalizes to an empty <classifier>.
	classifierNone = "none"

	// MaxPatchFileSize limits patch/properties file size to prevent resource exhaustion.
	MaxPatchFileSize = 10 * 1024 * 1024 // 10 MB

	// MaxPomFileSize limits POM file size to prevent resource exhaustion.
	MaxPomFileSize = 10 * 1024 * 1024 // 10 MB
)

// Patch represents a Maven dependency patch.
// Ported from pombump/pkg/patch.go.
type Patch struct {
	GroupID    string `json:"groupId" yaml:"groupId"`
	ArtifactID string `json:"artifactId" yaml:"artifactId"`
	Version    string `json:"version" yaml:"version"`
	Scope      string `json:"scope,omitempty" yaml:"scope,omitempty"`
	Type       string `json:"type,omitempty" yaml:"type,omitempty"`
	// Classifier selects which classifier variants of an artifact the patch
	// governs:
	//   - unset/empty: every variant — the classifier-less dependency and all
	//     classifier'd ones (e.g. all of netty's native transports at once).
	//   - "none" (classifierNone): only the classifier-less dependency. Use this
	//     to pin just the plain artifact when classifier'd siblings also exist.
	//   - a value (e.g. osx-x86_64): only that exact classifier.
	Classifier string `json:"classifier,omitempty" yaml:"classifier,omitempty"`
}

// depMatchesPatch reports whether a parsed POM dependency is governed by a
// patch. The groupId and artifactId must always match; the classifier field
// then selects which variants are in scope:
//   - unset/empty: any classifier (including classifier-less) — a wildcard.
//   - classifierNone ("none"): only the classifier-less dependency.
//   - any other value: only the dependency with that exact classifier.
//
// Type and scope are not part of the match — they are written onto the entry,
// not used to identify it. Type in particular is excluded because it defaults
// to "jar" on a patch while a dependency that omits <type> parses as empty, so
// matching on it would miss the common case.
func depMatchesPatch(dep gopom.Dependency, patch Patch) bool {
	if dep.GroupID != patch.GroupID || dep.ArtifactID != patch.ArtifactID {
		return false
	}
	switch patch.Classifier {
	case "":
		return true
	case classifierNone:
		return dep.Classifier == ""
	default:
		return dep.Classifier == patch.Classifier
	}
}

// normalizeClassifier resolves a patch's classifier selector to the literal
// <classifier> it pins: the classifierNone sentinel (and the empty wildcard)
// resolve to the classifier-less form, while a concrete classifier is itself.
// It keeps the sentinel from ever reaching the POM.
func normalizeClassifier(classifier string) string {
	if classifier == classifierNone {
		return ""
	}
	return classifier
}

// depIdentityKey is the dedup/lookup key for a Maven coordinate. A
// classifier-less coordinate uses the plain "group:artifact" form; a
// classifier'd coordinate appends ":classifier".
func depIdentityKey(groupID, artifactID, classifier string) string {
	if classifier == "" {
		return groupID + ":" + artifactID
	}
	return groupID + ":" + artifactID + ":" + classifier
}

// PatchList represents a list of patches from a YAML file.
type PatchList struct {
	Patches []Patch `json:"patches" yaml:"patches"`
}

// PropertyPatch represents a property override.
type PropertyPatch struct {
	Property string `json:"property" yaml:"property"`
	Value    string `json:"value" yaml:"value"`
}

// PropertyList represents a list of property patches from a YAML file.
type PropertyList struct {
	Properties []PropertyPatch `json:"properties" yaml:"properties"`
}

// pomPropertyUpdate keeps one requested property update tied to the POM that defines it.
type pomPropertyUpdate struct {
	pomFile       string
	propertyName  string
	propertyValue string
}

// dependencyPropertyUpdates moves property-backed dependency patches onto the
// POM that defines the property. rootDir bounds the parent chain traversal.
// A patch older than the property's current value is skipped and returned in
// skipped instead of becoming a property update.
func dependencyPropertyUpdates(ctx context.Context, pomPath string, patches []Patch, explicitProperties map[string]string, rootDir string) ([]Patch, []pomPropertyUpdate, []Patch, error) {
	if len(patches) == 0 {
		return patches, nil, nil, nil
	}

	// We need the current POM contents to know whether a dependency version is
	// inline or backed by a Maven property reference like ${version.netty}.
	project, err := ParsePom(pomPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to parse POM: %w", err)
	}

	// matchedPatches are removed from the direct dependency patch list because
	// they will be applied through propertyUpdates instead.
	matchedPatches := make(map[Patch]struct{})
	// Multiple dependencies can share one property; all requested values must agree.
	propertyValues := make(map[string]string)
	// skippedProperties records properties whose requested value was older than
	// the current one, so later patches reading the same property are skipped too.
	skippedProperties := make(map[string]struct{})
	var propertyUpdates []pomPropertyUpdate
	var skipped []Patch
	// parsed caches the POMs read to compare property values, starting with
	// the one already parsed above.
	parsed := map[string]*gopom.Project{pomPath: project}

	// Check both regular dependencies and dependencyManagement entries.
	dependencySets := []*[]gopom.Dependency{project.Dependencies}
	if project.DependencyManagement != nil {
		dependencySets = append(dependencySets, project.DependencyManagement.Dependencies)
	}

	for _, deps := range dependencySets {
		if deps == nil {
			continue
		}
		for _, dep := range *deps {
			if !isPropertyReference(dep.Version) {
				continue
			}
			propertyName := strings.TrimSuffix(strings.TrimPrefix(dep.Version, "${"), "}")
			for _, patch := range patches {
				// Only dependency patches matching this exact dependency can move
				// from a direct version change to a property update.
				if !depMatchesPatch(dep, patch) {
					continue
				}
				// This patch is handled by updating the referenced property.
				matchedPatches[patch] = struct{}{}
				// Explicit property updates are appended by Maven.Update below.
				if explicitValue, explicit := explicitProperties[propertyName]; explicit {
					if patch.Version != "" && explicitValue != patch.Version {
						return nil, nil, nil, fmt.Errorf("%w: dependency %s:%s requests %s but property %s is explicitly set to %s",
							ErrVersionConflict, patch.GroupID, patch.ArtifactID, patch.Version, propertyName, explicitValue)
					}
					// The explicit value is skipped later when it is a downgrade. Its
					// readers are held back here, so their family is not split.
					if current, ok := currentPropertyValue(ctx, parsed, pomPath, rootDir, propertyName); ok && patch.Version != "" && mavenversion.IsDowngrade(current, explicitValue) {
						skipped = append(skipped, patch)
					}
					continue
				}
				// A versionless entry only sets scope; it must not write an
				// empty value into the property.
				if patch.Version == "" {
					clog.InfoContextf(ctx, "Found %s:%s — patch has no version, preserving property %s",
						patch.GroupID, patch.ArtifactID, propertyName)
					continue
				}
				if propertyValue, alreadySet := propertyValues[propertyName]; alreadySet {
					if propertyValue != patch.Version {
						return nil, nil, nil, fmt.Errorf("%w: dependencies using property %s request both %s and %s",
							ErrVersionConflict, propertyName, propertyValue, patch.Version)
					}
					if _, skip := skippedProperties[propertyName]; skip {
						skipped = append(skipped, patch)
						continue
					}
					clog.InfoContextf(ctx, "Patching %s:%s via property %s to %s (property already updated)",
						patch.GroupID, patch.ArtifactID, dep.Version, propertyValue)
					continue
				}

				// project.version is a Maven built-in that mirrors the project's own <version>
				// tag; skip with an informational message instead of failing.
				if propertyName == "project.version" {
					clog.InfoContextf(ctx, "Skipping %s:%s: uses ${project.version} which is the project's own version tag, not a configurable property",
						patch.GroupID, patch.ArtifactID)
					continue
				}

				// Reuse the existing resolver so current-vs-parent ownership stays consistent.
				propertyPomPath, err := resolvePropertyPomPath(ctx, pomPath, propertyName, rootDir)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("failed to resolve file where property %s is set: %w", propertyName, err)
				}
				// Recorded before the downgrade check so a conflicting request for
				// the same property is still an error.
				propertyValues[propertyName] = patch.Version
				if current, ok := currentPropertyValue(ctx, parsed, pomPath, rootDir, propertyName); ok && mavenversion.IsDowngrade(current, patch.Version) {
					clog.WarnContextf(ctx, "Skipping %s:%s: requested version %s is older than %s set by property %s",
						patch.GroupID, patch.ArtifactID, patch.Version, current, propertyName)
					skippedProperties[propertyName] = struct{}{}
					skipped = append(skipped, patch)
					continue
				}
				clog.InfoContextf(ctx, "Patching %s:%s via property %s in %s to %s",
					patch.GroupID, patch.ArtifactID, dep.Version, propertyPomPath, patch.Version)
				propertyUpdates = append(propertyUpdates, pomPropertyUpdate{
					pomFile:       propertyPomPath,
					propertyName:  propertyName,
					propertyValue: patch.Version,
				})
			}
		}
	}

	// Return only direct dependency patches; property-backed patches moved above.
	remainingPatches := make([]Patch, 0, len(patches)-len(matchedPatches))
	for _, patch := range patches {
		if _, matched := matchedPatches[patch]; !matched {
			remainingPatches = append(remainingPatches, patch)
		}
	}
	return remainingPatches, propertyUpdates, skipped, nil
}

// propertyValueIn returns the value the POM at pomPath sets for property,
// parsing each POM at most once through parsed. It is false when the POM
// cannot be read or does not set the property.
func propertyValueIn(parsed map[string]*gopom.Project, pomPath, property string) (string, bool) {
	project, ok := parsed[pomPath]
	if !ok {
		var err error
		if project, err = ParsePom(pomPath); err != nil {
			return "", false
		}
		parsed[pomPath] = project
	}
	if project.Properties == nil {
		return "", false
	}
	value, ok := project.Properties.Entries[property]
	return value, ok
}

// currentPropertyValue returns the value property has in the POM that sets it,
// following ${...} references to other properties, which can be set in a
// parent POM. It is false when the property is unset, a reference cannot be
// followed, or a reference loops.
func currentPropertyValue(ctx context.Context, parsed map[string]*gopom.Project, pomPath, rootDir, property string) (string, bool) {
	seen := make(map[string]struct{})
	for {
		if _, loop := seen[property]; loop {
			return "", false
		}
		seen[property] = struct{}{}
		setIn, err := resolvePropertyPomPath(ctx, pomPath, property, rootDir)
		if err != nil {
			return "", false
		}
		value, ok := propertyValueIn(parsed, setIn, property)
		if !ok || !isPropertyReference(value) {
			return value, ok
		}
		property = strings.TrimSuffix(strings.TrimPrefix(value, "${"), "}")
	}
}

// UpdatePom updates a POM file with the given patches and properties.
// Returns the marshaled XML content of the updated POM.
func UpdatePom(ctx context.Context, pomPath string, patches []Patch, properties map[string]string) ([]byte, error) {
	return updatePom(ctx, pomPath, patches, properties, nil)
}

// updatePom is UpdatePom with the patches already skipped as downgrades
// elsewhere, so undeclared members of their family are held back too.
func updatePom(ctx context.Context, pomPath string, patches []Patch, properties map[string]string, skipped []Patch) ([]byte, error) {
	// Parse the POM
	project, err := ParsePom(pomPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse POM: %w", err)
	}

	// Apply patches
	project, err = patchProject(ctx, project, patches, properties, skipped)
	if err != nil {
		return nil, fmt.Errorf("failed to patch project: %w", err)
	}

	// Marshal back to XML
	xmlBytes, err := project.Marshal()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal POM: %w", err)
	}

	clog.InfoContextf(ctx, "Successfully updated POM file")
	return xmlBytes, nil
}

// isPropertyReference checks if a version string is a Maven property reference.
func isPropertyReference(version string) bool {
	return strings.HasPrefix(version, "${") && strings.HasSuffix(version, "}")
}

// resolveVersion returns the concrete version for a dep: if the version is a
// property reference (e.g. ${log4j.version}), it looks up the value in the
// project's Properties; otherwise it returns the version unchanged.
func resolveVersion(version string, properties *gopom.Properties) string {
	if !isPropertyReference(version) || properties == nil {
		return version
	}
	propName := strings.TrimSuffix(strings.TrimPrefix(version, "${"), "}")
	if v, ok := properties.Entries[propName]; ok {
		return v
	}
	return version
}

// PatchProject updates a gopom.Project with the given patches and properties.
// applyPatchesToDeps applies patches to a dep slice in place, removing matched
// entries from missingDeps. A nil deps slice is a no-op.
// A patch whose version is empty is treated as a scope-only entry: if the dep
// already exists its version is preserved; if absent it stays in missingDeps
// so it is later added to DependencyManagement without a <version> element.
// When a dependency version is a property reference (e.g. ${log4j2.version}),
// the property is automatically added to propertyPatches so it gets updated.
// A patch older than the dependency's literal version is skipped and
// returned.
func applyPatchesToDeps(ctx context.Context, deps *[]gopom.Dependency, patches []Patch, missingDeps map[Patch]struct{}, propertyPatches map[string]string, applied map[Patch]struct{}) []Patch {
	if deps == nil {
		return nil
	}
	var skipped []Patch
	for i, dep := range *deps {
		clog.DebugContextf(ctx, "Checking dependency: %s:%s @ %s", dep.GroupID, dep.ArtifactID, dep.Version)
		for _, patch := range patches {
			if !depMatchesPatch(dep, patch) {
				continue
			}
			// A patch with no version is a scope-only entry (e.g. scope: provided
			// to suppress a relocated artifact). Don't overwrite the existing
			// version, or the property it reads.
			if patch.Version == "" {
				clog.InfoContextf(ctx, "Found %s:%s — patch has no version, preserving existing version %s",
					patch.GroupID, patch.ArtifactID, dep.Version)
				delete(missingDeps, patch)
				continue
			}
			if isPropertyReference(dep.Version) {
				propName := strings.TrimSuffix(strings.TrimPrefix(dep.Version, "${"), "}")
				if _, alreadySet := propertyPatches[propName]; !alreadySet {
					clog.InfoContextf(ctx, "Patching %s:%s via property %s to %s",
						patch.GroupID, patch.ArtifactID, dep.Version, patch.Version)
					propertyPatches[propName] = patch.Version
				} else {
					clog.InfoContextf(ctx, "Patching %s:%s via property %s to %s (property already updated)",
						patch.GroupID, patch.ArtifactID, dep.Version, propertyPatches[propName])
				}
				delete(missingDeps, patch)
				continue
			}
			if mavenversion.IsDowngrade(dep.Version, patch.Version) {
				clog.WarnContextf(ctx, "Skipping %s:%s: requested version %s is older than %s already set",
					patch.GroupID, patch.ArtifactID, patch.Version, dep.Version)
				delete(missingDeps, patch)
				skipped = append(skipped, patch)
				continue
			}
			clog.InfoContextf(ctx, "Patching %s:%s from %s to %s (scope: %s)",
				patch.GroupID, patch.ArtifactID, dep.Version, patch.Version, patch.Scope)
			(*deps)[i].Version = patch.Version
			applied[patch] = struct{}{}
			delete(missingDeps, patch)
		}
	}
	return skipped
}

// unappliedPatches returns the patches that no entry took, so a patch that
// updated one entry is not reported as skipped because another entry is newer.
func unappliedPatches(patches []Patch, applied map[Patch]struct{}) []Patch {
	var out []Patch
	for _, patch := range patches {
		if _, ok := applied[patch]; !ok {
			out = append(out, patch)
		}
	}
	return out
}

// PatchProject applies dependency and property patches to a parsed pom.xml.
// project is a gopom.Project — a Go struct that mirrors the Maven POM XML
// schema and can be round-tripped back to XML via project.Marshal().
//
// A dependency patch that reads a ${property} is skipped with the property
// when the POM already sets a newer value, and the rest of its family is held
// back as well.
func PatchProject(ctx context.Context, project *gopom.Project, patches []Patch, propertyPatches map[string]string) (*gopom.Project, error) {
	return patchProject(ctx, project, patches, propertyPatches, nil)
}

// patchProject is PatchProject with the patches already skipped as
// downgrades elsewhere (for example through a property in a parent POM).
//
// Families such as jackson or netty are pinned in lockstep. A patch for a
// dependency the POM does not declare is held back when a patch in the same
// group at the same version was skipped, so the family is not split between
// the newer version that was kept and the older pinned one.
func patchProject(ctx context.Context, project *gopom.Project, patches []Patch, propertyPatches map[string]string, skipped []Patch) (*gopom.Project, error) {
	if propertyPatches == nil {
		propertyPatches = make(map[string]string)
	}

	if project == nil {
		return nil, ErrProjectNil
	}

	// Track dependencies that weren't found (will be added to DependencyManagement)
	missingDeps := make(map[Patch]struct{}, len(patches))
	for _, p := range patches {
		clog.InfoContextf(ctx, "Processing patch: %s:%s @ %s", p.GroupID, p.ArtifactID, p.Version)
		missingDeps[p] = struct{}{}
	}

	// applied records the patches written to at least one entry, across both
	// dependency lists and the property hold-back below.
	applied := make(map[Patch]struct{})
	skipped = append(skipped, applyPatchesToDeps(ctx, project.Dependencies, patches, missingDeps, propertyPatches, applied)...)
	if project.DependencyManagement != nil {
		skipped = append(skipped, applyPatchesToDeps(ctx, project.DependencyManagement.Dependencies, patches, missingDeps, propertyPatches, applied)...)
	}
	// A property skipped below, as a downgrade, holds back the patches that read it.
	skipped = append(skipped, heldPropertyPatches(project, patches, propertyPatches)...)
	skipped = unappliedPatches(skipped, applied)

	// Add missing dependencies to DependencyManagement
	if len(missingDeps) > 0 {
		if project.DependencyManagement == nil {
			project.DependencyManagement = &gopom.DependencyManagement{
				Dependencies: &[]gopom.Dependency{},
			}
		} else if project.DependencyManagement.Dependencies == nil {
			project.DependencyManagement.Dependencies = &[]gopom.Dependency{}
		}

		// Walk patches rather than the map so additions keep the request order
		// and the same request always writes the same POM.
		for _, md := range patches {
			if _, missing := missingDeps[md]; !missing {
				continue
			}
			delete(missingDeps, md)
			if kept, held := keptFamilyMember(md, skipped); held {
				clog.WarnContextf(ctx, "Skipping %s:%s: %s:%s in the same group is kept at a newer version than the requested %s",
					md.GroupID, md.ArtifactID, kept.GroupID, kept.ArtifactID, md.Version)
				continue
			}
			clog.InfoContextf(ctx, "Adding missing dependency: %s:%s @ %s", md.GroupID, md.ArtifactID, md.Version)
			// A wildcard (unset) or "none" patch that matched nothing falls back to
			// pinning the plain classifier-less artifact.
			*project.DependencyManagement.Dependencies = append(*project.DependencyManagement.Dependencies, gopom.Dependency{
				GroupID:    md.GroupID,
				ArtifactID: md.ArtifactID,
				Version:    md.Version,
				Scope:      md.Scope,
				Type:       md.Type,
				Classifier: normalizeClassifier(md.Classifier),
			})
		}
	}

	// Update properties
	if len(propertyPatches) == 0 {
		return project, nil
	}

	// Initialize properties if nil
	if project.Properties == nil {
		project.Properties = &gopom.Properties{Entries: propertyPatches}
		return project, nil
	}

	// Update existing properties. A value older than the one the POM already
	// sets is skipped, whether it came from an explicit property or from a
	// dependency that reads the property.
	for k, v := range propertyPatches {
		val, exists := project.Properties.Entries[k]
		if exists {
			if mavenversion.IsDowngrade(val, v) {
				clog.WarnContextf(ctx, "Skipping property %s: requested version %s is older than %s already set", k, v, val)
				continue
			}
			clog.InfoContextf(ctx, "Updating property: %s from %s to %s", k, val, v)
			project.Properties.Entries[k] = v
		}
	}

	return project, nil
}

// heldPropertyPatches returns the patches that read a property whose requested
// value is older than the one the POM already sets. The property update is
// skipped as a downgrade, so these patches count as skipped and their undeclared
// family is held back with them.
func heldPropertyPatches(project *gopom.Project, patches []Patch, propertyPatches map[string]string) []Patch {
	if project.Properties == nil {
		return nil
	}
	sets := []*[]gopom.Dependency{project.Dependencies}
	if project.DependencyManagement != nil {
		sets = append(sets, project.DependencyManagement.Dependencies)
	}
	var held []Patch
	for _, deps := range sets {
		if deps == nil {
			continue
		}
		for _, dep := range *deps {
			if !isPropertyReference(dep.Version) {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(dep.Version, "${"), "}")
			requested, ok := propertyPatches[name]
			if !ok {
				continue
			}
			current, exists := project.Properties.Entries[name]
			if !exists || !mavenversion.IsDowngrade(current, requested) {
				continue
			}
			for _, patch := range patches {
				if patch.Version != "" && depMatchesPatch(dep, patch) {
					held = append(held, patch)
				}
			}
		}
	}
	return held
}

// keptFamilyMember returns a skipped patch in the same group and at the same
// requested version as p, if there is one.
func keptFamilyMember(p Patch, skipped []Patch) (Patch, bool) {
	i := slices.IndexFunc(skipped, func(s Patch) bool {
		return s.GroupID == p.GroupID && s.Version == p.Version
	})
	if i < 0 {
		return Patch{}, false
	}
	return skipped[i], true
}

// resolvePropertyPomPath returns the current or parent POM file that defines property.
// rootDir is the project root boundary: traversal stops if the next parent would escape it.
func resolvePropertyPomPath(ctx context.Context, pomPath, property, rootDir string) (string, error) {
	currentPath := pomPath
	visited := make(map[string]struct{})
	checkedParent := false
	var boundaryErr error // non-nil if parent chain was cut short by root boundary

	for {
		pathKey, err := pomPathKey(currentPath)
		if err != nil {
			return "", fmt.Errorf("failed to resolve POM path %s while resolving property %s: %w", currentPath, property, err)
		}
		if _, seen := visited[pathKey]; seen {
			return "", fmt.Errorf("%w: property %s not found in parent POM chain; cycle detected at %s", ErrPropertyNotFound, property, currentPath)
		}
		visited[pathKey] = struct{}{}

		project, err := ParsePom(currentPath)
		if err != nil {
			if currentPath == pomPath {
				return "", fmt.Errorf("failed to parse POM: %w", err)
			}
			return "", fmt.Errorf("failed to parse parent POM %s while resolving property %s: %w", currentPath, property, err)
		}
		if projectHasProperty(project, property) {
			clog.InfoContextf(ctx, "Property %s found in %s", property, currentPath)
			return currentPath, nil
		}

		parentPath, hasParent := parentPomPath(currentPath, project)
		if !hasParent {
			break
		}

		// A non-existent parent path just means the chain ended (e.g. the
		// Maven default ../pom.xml when no parent is on disk). Treat it
		// the same as !hasParent rather than as a boundary violation.
		if _, err := os.Stat(parentPath); errors.Is(err, os.ErrNotExist) {
			break
		}

		// Stop traversal if the next parent escapes the project root boundary.
		if err := pathutil.ValidatePathWithinRoot(rootDir, parentPath); err != nil {
			boundaryErr = err
			break
		}

		checkedParent = true
		currentPath = parentPath
	}

	// Parent chain exhausted — fall back to scanning the project tree for a
	// sibling module that defines the property.
	projectRoot := findProjectRoot(filepath.Dir(pomPath), rootDir)
	for _, candidate := range findMavenPoms(projectRoot) {
		// Skip POMs we already checked via the parent chain.
		candidateKey, err := pomPathKey(candidate)
		if err != nil {
			continue
		}
		if _, seen := visited[candidateKey]; seen {
			continue
		}
		project, err := ParsePom(candidate)
		if err != nil {
			continue
		}
		if projectHasProperty(project, property) {
			clog.InfoContextf(ctx, "Property %s found via project tree walk in %s", property, candidate)
			return candidate, nil
		}
	}

	// If the parent chain was stopped by a root boundary violation, surface
	// that as the primary error — the property may exist outside the allowed
	// tree and the caller needs to know.
	if boundaryErr != nil {
		return "", boundaryErr
	}

	if !checkedParent {
		return "", fmt.Errorf("%w: property %s not found in %s or project tree", ErrPropertyNotFound, property, pomPath)
	}
	return "", fmt.Errorf("%w: property %s not found in %s or parent POM chain or project tree", ErrPropertyNotFound, property, pomPath)
}

func parentPomPath(pomPath string, project *gopom.Project) (string, bool) {
	if project == nil || project.Parent == nil {
		return "", false
	}

	relativePath := strings.TrimSpace(project.Parent.RelativePath)
	if relativePath == "" {
		relativePath = filepath.Join("..", "pom.xml")
	}
	if filepath.IsAbs(relativePath) {
		return pomPathFromParentPath(filepath.Clean(relativePath)), true
	}
	return pomPathFromParentPath(filepath.Clean(filepath.Join(filepath.Dir(pomPath), relativePath))), true
}

func pomPathFromParentPath(path string) string {
	// Maven relativePath can point at a directory; in that case use its pom.xml.
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Join(path, DefaultManifestFile)
	}
	return path
}

func pomPathKey(path string) (string, error) {
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(pathAbs), nil
}

// projectHasProperty reports whether the parsed POM defines name in <properties>.
func projectHasProperty(project *gopom.Project, name string) bool {
	if project == nil || project.Properties == nil || project.Properties.Entries == nil {
		return false
	}
	_, exists := project.Properties.Entries[name]
	return exists
}

func pomProperties(ctx context.Context, pomPath string, project *gopom.Project) *gopom.Properties {
	properties := make(map[string]string)
	projects := make([]*gopom.Project, 0)
	currentPath := pomPath
	currentProject := project
	visited := make(map[string]struct{})

	for currentProject != nil {
		pathKey, err := pomPathKey(currentPath)
		if err != nil {
			clog.FromContext(ctx).Debugf("failed to resolve POM path %s while collecting properties: %v", currentPath, err)
			break
		}
		if _, seen := visited[pathKey]; seen {
			clog.FromContext(ctx).Debugf("detected parent POM cycle at %s while collecting properties", currentPath)
			break
		}
		visited[pathKey] = struct{}{}
		projects = append(projects, currentProject)

		parentPath, hasParent := parentPomPath(currentPath, currentProject)
		if !hasParent {
			break
		}
		parentProject, err := ParsePom(parentPath)
		if err != nil {
			clog.FromContext(ctx).Debugf("failed to parse parent POM %s while collecting properties: %v", parentPath, err)
			break
		}
		currentPath = parentPath
		currentProject = parentProject
	}

	for i := len(projects) - 1; i >= 0; i-- {
		if projects[i].Properties != nil {
			for k, v := range projects[i].Properties.Entries {
				properties[k] = v
			}
		}
	}
	if len(properties) == 0 {
		return nil
	}
	return &gopom.Properties{Entries: properties}
}

// ParsePom parses a POM file and returns a gopom.Project.
func ParsePom(pomPath string) (*gopom.Project, error) {
	// Check file size before reading to prevent resource exhaustion.
	fileInfo, err := os.Stat(pomPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat POM file %s: %w", pomPath, err)
	}
	if fileInfo.Size() > MaxPomFileSize {
		return nil, fmt.Errorf("%w: POM file %s is %d bytes (max: %d)", ErrFileTooLarge, pomPath, fileInfo.Size(), MaxPomFileSize)
	}

	project, err := gopom.Parse(pomPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse POM file %s: %w", pomPath, err)
	}
	return project, nil
}

// parsePatchesFromFile reads and parses patches from a YAML file.
func parsePatchesFromFile(ctx context.Context, patchFile string) ([]Patch, error) {
	var patchList PatchList
	absPath, err := filepath.Abs(patchFile)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve patch file path: %w", err)
	}
	file, err := os.Open(absPath) //nolint:gosec // G304: path is a user-supplied CLI flag resolved to absolute
	if err != nil {
		return nil, fmt.Errorf("failed reading file: %w", err)
	}
	// Ensure we handle err from file.Close()
	defer func() {
		if err := file.Close(); err != nil {
			clog.FromContext(ctx).Warnf("failed to close file: %v", err)
		}
	}()
	// Limit file size to prevent resource exhaustion
	byteValue, err := io.ReadAll(io.LimitReader(file, MaxPatchFileSize))
	if err != nil {
		return nil, fmt.Errorf("reading file: %w", err)
	}
	// Check if file was truncated (too large)
	if len(byteValue) >= MaxPatchFileSize {
		return nil, fmt.Errorf("%w: patch file (max: %d bytes)", ErrFileTooLarge, MaxPatchFileSize)
	}
	if err := yaml.Unmarshal(byteValue, &patchList); err != nil {
		return nil, err
	}
	for i := range patchList.Patches {
		if patchList.Patches[i].Scope == "" {
			patchList.Patches[i].Scope = defaultScope
		}
		if patchList.Patches[i].Type == "" {
			patchList.Patches[i].Type = defaultType
		}
	}
	return patchList.Patches, nil
}

// parsePatches parses Maven patches from a file or inline string.
// Ported from pombump/pkg/patch.go.
func parsePatches(ctx context.Context, patchFile, patchFlag string) ([]Patch, error) {
	if patchFile != "" {
		return parsePatchesFromFile(ctx, patchFile)
	}
	dependencies := strings.Split(patchFlag, " ")
	patches := []Patch{}
	for _, dep := range dependencies {
		if dep == "" {
			continue
		}
		parts := strings.Split(dep, "@")
		if len(parts) < 3 {
			return nil, fmt.Errorf("%w (%s): each dependency should be in the format <groupID@artifactID@version[@scope]>", ErrInvalidDependencyFormat, dep)
		}
		// Default scope
		scope := defaultScope
		if len(parts) >= 4 {
			scope = parts[3]
		}
		depType := defaultType
		if len(parts) >= 5 {
			depType = parts[4]
		}
		patches = append(patches, Patch{GroupID: parts[0], ArtifactID: parts[1], Version: parts[2], Scope: scope, Type: depType})
	}
	return patches, nil
}

// parsePropertiesFromFile reads and parses properties from a YAML file.
func parsePropertiesFromFile(ctx context.Context, propertyFile string) (map[string]string, error) {
	var propertyList PropertyList
	absPath, err := filepath.Abs(propertyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve properties file path: %w", err)
	}
	file, err := os.Open(absPath) //nolint:gosec // G304: path is a user-supplied CLI flag resolved to absolute
	if err != nil {
		return nil, fmt.Errorf("failed reading file: %w", err)
	}
	// Ensure we handle err from file.Close()
	defer func() {
		if err := file.Close(); err != nil {
			clog.FromContext(ctx).Warnf("failed to close file: %v", err)
		}
	}()
	// Limit file size to prevent resource exhaustion
	byteValue, err := io.ReadAll(io.LimitReader(file, MaxPatchFileSize))
	if err != nil {
		return nil, fmt.Errorf("reading file: %w", err)
	}
	// Check if file was truncated (too large)
	if len(byteValue) >= MaxPatchFileSize {
		return nil, fmt.Errorf("%w: properties file (max: %d bytes)", ErrFileTooLarge, MaxPatchFileSize)
	}
	if err := yaml.Unmarshal(byteValue, &propertyList); err != nil {
		return nil, err
	}
	propertiesPatches := make(map[string]string)
	for _, v := range propertyList.Properties {
		propertiesPatches[v.Property] = v.Value
	}
	return propertiesPatches, nil
}

// parseProperties parses Maven properties from a file or inline string.
// Ported from pombump/pkg/patch.go.
func parseProperties(ctx context.Context, propertyFile, propertiesFlag string) (map[string]string, error) {
	if propertyFile != "" {
		return parsePropertiesFromFile(ctx, propertyFile)
	}

	propertiesPatches := make(map[string]string)
	for prop := range strings.SplitSeq(propertiesFlag, " ") {
		if prop == "" {
			continue
		}
		parts := strings.Split(prop, "@")
		if len(parts) != 2 {
			return nil, fmt.Errorf("%w: each property should be in the format <property@value>", ErrInvalidPropertyFormat)
		}
		propertiesPatches[parts[0]] = parts[1]
	}

	return propertiesPatches, nil
}
