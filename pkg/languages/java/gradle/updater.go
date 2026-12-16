/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gradle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/omnibump/pkg/gradlefile"
	"github.com/chainguard-dev/omnibump/pkg/languages"
	"github.com/chainguard-dev/omnibump/pkg/languages/java/internal/mavenversion"
	"github.com/chainguard-dev/omnibump/pkg/pathutil"
)

var (
	// ErrVersionConflict is returned when two updates try to set different
	// versions for the same dependency, variable or catalog key.
	ErrVersionConflict = errors.New("conflicting version update detected")

	// ErrPropertyNotFound is returned when a requested property update does
	// not match any catalog version key, version variable or properties-file
	// entry in the project.
	ErrPropertyNotFound = errors.New("property not found")

	// ErrSymlinkTarget is returned when a build file omnibump would write
	// already exists as a symlink, which os.WriteFile would follow out of
	// the project root.
	ErrSymlinkTarget = errors.New("refusing to write through a symlink")
)

// document is the common surface of all parsed gradlefile documents the
// apply phase needs.
type document interface {
	Content() []byte
	Changed() bool
	ChangeCount() int
}

// updatePlan tracks the outcome of strategy resolution: edits are queued
// directly on the model's parsed documents; deps satisfied nowhere, and all
// coordinate swaps, are collected for the managed block in the settings script.
type updatePlan struct {
	model *projectModel

	// forced maps "group:artifact" to the version to pin via a
	// resolutionStrategy.force rule in the managed block. force pins to exactly
	// this version (overriding a higher already-selected one) and is exempt from
	// failOnVersionConflict(); see renderManagedBlock.
	forced map[string]string

	// substitutions are coordinate swaps (replace directives) applied via
	// dependencySubstitution in the managed block.
	substitutions []gradlefile.Substitution

	// requested tracks the version requested per routing target for
	// conflict detection, keyed by a human-readable target description.
	requested map[string]string

	// properties are the explicit property updates; they take precedence
	// over dependency-routed updates of the same key.
	properties map[string]string

	// extraConfigs names configurations beyond the compile/runtime classpaths
	// on which the managed pins must also be forced: those statically detected
	// as bundled into a shipped artifact (fat jar, capsule, war, ...) plus any
	// supplied explicitly via UpdateConfig.GradleForceConfigurations.
	extraConfigs []string

	// keptFamilies maps a requested group and version to a module of that
	// group the project keeps at a newer version; see findKeptFamilies.
	keptFamilies map[familyKey]string
}

// familyKey identifies the modules of one group requested at one version.
type familyKey struct {
	group, version string
}

// findKeptFamilies finds requested dependencies the project already declares
// at a newer version, keyed by group and requested version. Families such as
// jackson or netty are pinned in lockstep, so an undeclared member requested
// at the same version is held back with them rather than force-pinned below
// the member that was kept.
func findKeptFamilies(model *projectModel, deps []languages.Dependency) map[familyKey]string {
	kept := make(map[familyKey]string)
	for _, dep := range deps {
		if dep.Replace || dep.OldName != "" {
			continue
		}
		group, artifact, err := depCoordinates(dep)
		if err != nil {
			continue
		}
		module := group + ":" + artifact
		if olderThanDeclared(declaredVersions(model, module), dep.Version) {
			kept[familyKey{group, dep.Version}] = module
		}
	}
	return kept
}

// computeExtraConfigs unions the statically detected ship configurations with
// the operator-supplied opt-in list, returning a deduplicated, sorted set.
func computeExtraConfigs(model *projectModel, cfg *languages.UpdateConfig) []string {
	set := make(map[string]struct{})
	for _, n := range model.shipConfigurations() {
		set[n] = struct{}{}
	}
	for _, n := range cfg.GradleForceConfigurations {
		n = strings.TrimSpace(n)
		if n != "" {
			set[n] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// resolveUpdates routes every property and dependency update to its best
// definition site, queuing edits on the parsed documents. It mirrors Maven's
// precedence rules: explicit properties win over dependency patches that
// route to the same key, and conflicting versions for one target are an
// error.
func resolveUpdates(ctx context.Context, model *projectModel, cfg *languages.UpdateConfig) (*updatePlan, error) {
	plan := &updatePlan{
		model:        model,
		forced:       make(map[string]string),
		requested:    make(map[string]string),
		properties:   cfg.Properties,
		extraConfigs: computeExtraConfigs(model, cfg),
		keptFamilies: findKeptFamilies(model, cfg.Dependencies),
	}

	if err := plan.applyProperties(ctx); err != nil {
		return nil, err
	}

	for _, dep := range cfg.Dependencies {
		if dep.Replace || dep.OldName != "" {
			if err := plan.applyReplace(ctx, dep); err != nil {
				return nil, err
			}
			continue
		}
		if err := plan.applyDependency(ctx, dep); err != nil {
			return nil, err
		}
	}

	return plan, nil
}

// applyReplace records a coordinate swap (a replace directive). The old
// module ("group:artifact") is redirected to the new module at the requested
// version via a dependencySubstitution rule in the managed block, covering
// both declared and transitive requests for the old coordinate.
func (p *updatePlan) applyReplace(ctx context.Context, dep languages.Dependency) error {
	if dep.Version == "" {
		clog.WarnContextf(ctx, "Skipping replace %s: no target version", dep.OldName)
		return nil
	}
	oldGroup, oldArtifact := parseDependencyName(dep.OldName)
	if oldGroup == "" || oldArtifact == "" {
		return fmt.Errorf("%w: replace from %q (expected groupId:artifactId)",
			errMissingCoordinates, dep.OldName)
	}
	// The new coordinate goes through depCoordinates so it honours groupId/
	// artifactId metadata the same way a normal dependency does.
	newGroup, newArtifact, err := depCoordinates(dep)
	if err != nil {
		return fmt.Errorf("replace to %q: %w", dep.Name, err)
	}
	oldModule := oldGroup + ":" + oldArtifact
	newModule := newGroup + ":" + newArtifact
	if err := p.requireVersion("substitution "+oldModule, dep.Version); err != nil {
		return err
	}
	clog.InfoContextf(ctx, "Substituting %s with %s:%s via dependencySubstitution", oldModule, newModule, dep.Version)
	p.substitutions = append(p.substitutions, gradlefile.Substitution{
		OldModule: oldModule,
		NewModule: newModule,
		Version:   dep.Version,
	})
	return nil
}

// olderThanDeclared reports whether version is older than the highest of the
// declared versions. Declared values that are not concrete versions are ignored.
func olderThanDeclared(declared []string, version string) bool {
	return mavenversion.GradleIsDowngrade(mavenversion.GradleHighest(plainVersions(declared)), version)
}

// plainVersions returns versions without any classifier or extension suffix,
// so "2.0.61.Final:linux-x86_64" compares as 2.0.61.Final.
func plainVersions(versions []string) []string {
	plain := make([]string, len(versions))
	for i, v := range versions {
		plain[i], _ = gradlefile.SplitVersionSuffix(v)
	}
	return plain
}

// keepsSite reports whether a definition site already holds version or a
// newer one, so the update leaves it alone. A classifier or extension suffix
// on the site's value is not part of the version.
func keepsSite(current, version string) bool {
	plain, _ := gradlefile.SplitVersionSuffix(current)
	return mavenversion.GradleAtLeast(plain, version)
}

// sitesBelow returns the definition sites holding a version older than
// version. Sites already at or above it are left out.
func sitesBelow(sites []editSite, version string) []editSite {
	var below []editSite
	for _, site := range sites {
		if !keepsSite(site.value(), version) {
			below = append(below, site)
		}
	}
	return below
}

// requireVersion records the version requested for a routing target and
// errors when a different version was already requested for it.
func (p *updatePlan) requireVersion(target, version string) error {
	if existing, ok := p.requested[target]; ok && existing != version {
		return fmt.Errorf("%w: %s requested at both %s and %s", ErrVersionConflict, target, existing, version)
	}
	p.requested[target] = version
	return nil
}

// applyProperties applies cfg.Properties to their definition sites. The
// lookup order mirrors the mechanisms' specificity: catalog version keys
// first, then version variables (gradle.properties, ext definitions,
// version.properties files). A property found nowhere is a hard error,
// matching Maven.
func (p *updatePlan) applyProperties(ctx context.Context) error {
	names := make([]string, 0, len(p.properties))
	for name := range p.properties {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		value := p.properties[name]
		if err := p.requireVersion("property "+name, value); err != nil {
			return err
		}
		catalogSites := toEditSites(p.model.catalogVersionSites[name])
		variableSites := toEditSites(p.model.variableSitesFor(name))
		switch {
		case len(catalogSites) > 0:
			if len(variableSites) > 0 {
				clog.WarnContextf(ctx, "Property %s matches both a catalog version key and a variable; updating the catalog key", name)
			}
			for _, site := range sitesBelow(catalogSites, value) {
				if err := site.set(value); err != nil {
					return fmt.Errorf("failed to update catalog version %s in %s: %w", name, site.path(), err)
				}
				clog.InfoContextf(ctx, "Updating catalog version %s from %s to %s in %s", name, site.value(), value, site.path())
			}
		case len(variableSites) > 0:
			for _, site := range sitesBelow(variableSites, value) {
				if err := site.set(value); err != nil {
					return fmt.Errorf("failed to update variable %s in %s: %w", name, site.path(), err)
				}
				clog.InfoContextf(ctx, "Updating variable %s from %s to %s in %s", name, site.value(), value, site.path())
			}
		default:
			return fmt.Errorf("%w: %s is not a catalog version key, version variable or properties-file entry", ErrPropertyNotFound, name)
		}
	}
	return nil
}

// applyDependency routes one dependency update. Every definition site found
// for the module that is older than the request is updated (catalog entries,
// declarations, variables they reference); when no site exists at all the
// module is recorded for the
// managed block as a resolutionStrategy.force pin so the bumped version
// still applies to transitive-only modules.
func (p *updatePlan) applyDependency(ctx context.Context, dep languages.Dependency) error {
	if dep.Version == "" {
		clog.WarnContextf(ctx, "Skipping dependency %s: no target version", depDisplayName(dep))
		return nil
	}
	group, artifact, err := depCoordinates(dep)
	if err != nil {
		return err
	}
	module := group + ":" + artifact

	if dep.Scope != "" || dep.Type != "" {
		clog.DebugContextf(ctx, "Ignoring scope/type for %s: not applicable to Gradle", module)
	}

	// When the project declares a newer version, the managed force pin is set to
	// the highest declared version so no declared site is lowered; see the
	// newer case below. The definition sites are still routed, and only the
	// ones older than the request are edited.
	declared := declaredVersions(p.model, module)
	newer := olderThanDeclared(declared, dep.Version)
	kept, keptFamily := p.keptFamilies[familyKey{group, dep.Version}]
	keptFamily = keptFamily && len(declared) == 0

	catalogHandled, err := p.applyCatalogTier(ctx, module, dep.Version)
	if err != nil {
		return err
	}
	declHandled, err := p.applyDeclarationTier(ctx, module, artifact, dep.Version)
	if err != nil {
		return err
	}
	ruleHandled, err := p.applyRuleTier(ctx, module, group, artifact, dep.Version)
	if err != nil {
		return err
	}

	// Pin every bump in the managed block via resolutionStrategy.force, in
	// addition to any in-place edit. A declared coordinate edited only in the
	// module(s) that declare it still resolves to its old version in sibling
	// submodules that pull it transitively; under failOnVersionConflict() the
	// two collide (e.g. commons-io 2.17.0 in ml-commons' plugin/ml-algorithms
	// vs 2.15.1 transitively in opensearch-ml-memory). The force pin applies
	// the bump uniformly to every subproject classpath, so a bump is never
	// partial across a multi-module build.
	//
	// Only real "group:artifact" coordinates can be force-pinned. Some in-place
	// mechanisms match by an alias that is not a coordinate (Spring Boot's
	// library("Commons Lang3") display names); those govern versions centrally
	// already, so skip the force pin rather than emit an invalid rule.
	if gradlefile.ValidateModule(module) == nil {
		switch {
		case newer:
			highest := mavenversion.GradleHighest(plainVersions(declared))
			own := mavenversion.GradleHighest(plainVersions(ownDeclaredVersions(p.model, module)))
			switch {
			case own == highest:
				clog.WarnContextf(ctx, "Pinning %s to %s, the highest version the project declares, instead of %s", module, highest, dep.Version)
				p.forced[module] = highest
			case own != "" && !mavenversion.GradleAtLeast(own, dep.Version):
				// An earlier managed pin below the request would win on every
				// classpath, so the request replaces it.
				clog.WarnContextf(ctx, "Pinning %s to %s: an earlier managed pin is %s, below the request, and the newest declared version (%s) comes from a group-wide resolution rule", module, dep.Version, own, highest)
				p.forced[module] = dep.Version
			default:
				clog.WarnContextf(ctx, "Not pinning %s: the newest declared version (%s) comes from a group-wide resolution rule, which may not cover this module", module, highest)
			}
		case keptFamily:
			clog.WarnContextf(ctx, "Not pinning %s to %s: %s in the same group is kept at a newer version", module, dep.Version, kept)
		default:
			if err := p.requireVersion("dependency "+module, dep.Version); err != nil {
				return err
			}
			p.forced[module] = dep.Version
		}
	}

	if !catalogHandled && !declHandled && !ruleHandled && !newer && !keptFamily {
		clog.InfoContextf(ctx, "Dependency %s not declared in any Gradle file: pinning via managed block force", module)
	}
	return nil
}

// applyCatalogTier updates version-catalog entries for module: the
// referenced [versions] key, or the library's inline version. Strictly
// blocks tied to the module's catalog alias are kept consistent.
func (p *updatePlan) applyCatalogTier(ctx context.Context, module, version string) (bool, error) {
	handled := false

	for _, site := range p.model.catalogLibrarySites[module] {
		library := site.library
		switch {
		case library.VersionRef != "":
			ok, err := p.applyCatalogRef(ctx, module, library.VersionRef, version)
			if err != nil {
				return false, err
			}
			handled = handled || ok
		case library.Version != "":
			// Settings-script catalogs only declare libraries via
			// versionRef, so inline versions always live in a TOML catalog.
			if site.catalog == nil {
				continue
			}
			if err := p.requireVersion("dependency "+module, version); err != nil {
				return false, err
			}
			if keepsSite(library.Version, version) {
				handled = true
				continue
			}
			if err := site.catalog.SetLibraryVersion(library, version); err != nil {
				return false, fmt.Errorf("failed to update catalog library %s in %s: %w", library.Alias, site.path(), err)
			}
			clog.InfoContextf(ctx, "Updating catalog library %s (%s) from %s to %s in %s",
				library.Alias, module, library.Version, version, site.path())
			handled = true
		}
	}

	return handled, nil
}

// editSite is one definition site of a keyed value (catalog version key or
// version variable) that can be rewritten in place.
type editSite interface {
	value() string
	set(value string) error
	path() string
}

// applyCatalogRef updates all definition sites of a catalog version key on
// behalf of module, honouring explicit-property precedence.
func (p *updatePlan) applyCatalogRef(ctx context.Context, module, key, version string) (bool, error) {
	return p.applyKeyedSites(ctx, module, "catalog version", key, version, toEditSites(p.model.catalogVersionSites[key]))
}

// toEditSites adapts a concrete site slice to the editSite interface.
func toEditSites[S editSite](sites []S) []editSite {
	adapted := make([]editSite, len(sites))
	for i, site := range sites {
		adapted[i] = site
	}
	return adapted
}

// applyRuleTier updates the version source of dependency resolve rules that
// match module: a rule reading a catalog version accessor routes to that
// [versions] key, a rule interpolating a variable routes to the variable's
// definition, and a rule with a literal version is edited in place. This
// links modules to their governing version when the project pins them only
// through resolutionStrategy.eachDependency (kafbat/kayenta pattern).
func (p *updatePlan) applyRuleTier(ctx context.Context, module, group, artifact, version string) (bool, error) {
	handled := false

	for _, site := range p.model.resolutionRuleSites[group] {
		rule := site.rule
		if rule.Artifact != "" && rule.Artifact != artifact {
			continue
		}
		switch {
		case rule.CatalogKey != "":
			ok, err := p.applyCatalogRef(ctx, module, rule.CatalogKey, version)
			if err != nil {
				return false, err
			}
			handled = handled || ok
		case rule.VarRef != "":
			ok, err := p.applyVariableOrCatalogRef(ctx, module, rule.VarRef, version, site.build)
			if err != nil {
				return false, err
			}
			handled = handled || ok
		case rule.Version != "":
			if err := p.requireVersion("dependency "+module, version); err != nil {
				return false, err
			}
			if keepsSite(rule.Version, version) {
				handled = true
				continue
			}
			if err := site.build.SetResolutionRuleVersion(rule, version); err != nil {
				return false, fmt.Errorf("failed to update resolution rule for %s in %s: %w", module, site.build.Path(), err)
			}
			clog.InfoContextf(ctx, "Patching %s via resolution rule from %s to %s in %s", module, rule.Version, version, site.build.Path())
			handled = true
		}
	}

	return handled, nil
}

// applyVariableOrCatalogRef routes a variable reference on behalf of a
// declaration in build from: definition sites visible to that build (ext
// properties, ext maps, properties files, and same-file locals) win;
// otherwise paths shaped like catalog version accessors (versions.x /
// libs.versions.x) fall back to the catalog version key they bridge to.
func (p *updatePlan) applyVariableOrCatalogRef(ctx context.Context, module, varPath, version string, from *gradlefile.BuildFile) (bool, error) {
	if _, explicit := p.properties[varPath]; !explicit && len(p.model.visibleVariableSites(varPath, from)) == 0 {
		if key, ok := p.model.catalogKeyForVarPath(varPath); ok {
			return p.applyCatalogRef(ctx, module, key, version)
		}
	}
	return p.applyVariableRef(ctx, module, varPath, version, from)
}

// applyVariableRef updates the definition sites of a version variable visible
// to build from, on behalf of module, honouring explicit-property precedence.
func (p *updatePlan) applyVariableRef(ctx context.Context, module, varPath, version string, from *gradlefile.BuildFile) (bool, error) {
	return p.applyKeyedSites(ctx, module, "variable", varPath, version, toEditSites(p.model.visibleVariableSites(varPath, from)))
}

// applyKeyedSites updates every definition site of a named key on behalf of
// module. Explicit cfg.Properties for the same key take precedence (a
// mismatching dependency version is a conflict); a key with no definition
// site is left to the caller's fallback handling.
func (p *updatePlan) applyKeyedSites(ctx context.Context, module, kind, key, version string, sites []editSite) (bool, error) {
	if explicit, isExplicit := p.properties[key]; isExplicit {
		if explicit != version {
			return false, fmt.Errorf("%w: dependency %s requests %s but property %s is explicitly set to %s",
				ErrVersionConflict, module, version, key, explicit)
		}
		clog.InfoContextf(ctx, "Dependency %s is covered by explicit property %s", module, key)
		return true, nil
	}

	if len(sites) == 0 {
		clog.WarnContextf(ctx, "Dependency %s references %s %s which is not defined in this project", module, kind, key)
		return false, nil
	}
	if err := p.requireVersion(kind+" "+key, version); err != nil {
		return false, err
	}
	for _, site := range sitesBelow(sites, version) {
		if err := site.set(version); err != nil {
			return false, fmt.Errorf("failed to update %s %s in %s: %w", kind, key, site.path(), err)
		}
		clog.InfoContextf(ctx, "Patching %s via %s %s in %s to %s", module, kind, key, site.path(), version)
	}
	return true, nil
}

// applyDeclarationTier updates direct build-script declarations of module:
// literal versions in place, variable-referenced versions at the variable's
// definition sites, and Spring Boot library() entries matched by artifact.
func (p *updatePlan) applyDeclarationTier(ctx context.Context, module, artifact, version string) (bool, error) {
	handled := false

	for _, site := range p.model.declarationSites[module] {
		decl := site.decl
		switch {
		case decl.VarRef != "":
			ok, err := p.applyVariableOrCatalogRef(ctx, module, decl.VarRef, version, site.build)
			if err != nil {
				return false, err
			}
			handled = handled || ok
		case decl.Version != "":
			if err := p.requireVersion("dependency "+module, version); err != nil {
				return false, err
			}
			if keepsSite(decl.Version, version) {
				handled = true
				continue
			}
			if err := site.build.SetDependencyVersion(decl, version); err != nil {
				return false, fmt.Errorf("failed to update %s in %s: %w", module, site.build.Path(), err)
			}
			clog.InfoContextf(ctx, "Patching %s from %s to %s in %s", module, decl.Version, version, site.build.Path())
			handled = true
		}
	}

	for _, site := range p.model.libraryFnSites[artifact] {
		if err := p.requireVersion("dependency "+module, version); err != nil {
			return false, err
		}
		if keepsSite(site.decl.Version, version) {
			handled = true
			continue
		}
		if err := site.build.SetDependencyVersion(site.decl, version); err != nil {
			return false, fmt.Errorf("failed to update library(%q) in %s: %w", artifact, site.build.Path(), err)
		}
		clog.InfoContextf(ctx, "Patching library(%q) from %s to %s in %s", artifact, site.decl.Version, version, site.build.Path())
		handled = true
	}

	return handled, nil
}

// apply writes every changed document back to disk, injecting the managed
// block (settings script) first when needed. Honors dry-run and validates
// every write stays within the project root.
func (p *updatePlan) apply(ctx context.Context, cfg *languages.UpdateConfig) error {
	newFilePath, newFileContent, err := p.injectManagedBlock(ctx)
	if err != nil {
		return err
	}

	changes := 0
	for _, path := range p.model.sortedFiles {
		doc := p.model.document(path)
		if doc == nil || !doc.Changed() {
			continue
		}
		if err := pathutil.ValidatePathWithinRoot(cfg.RootDir, path); err != nil {
			return fmt.Errorf("refusing to update %s: %w", path, err)
		}
		if cfg.DryRun {
			clog.InfoContextf(ctx, "Dry run mode: would write %d change(s) to %s", doc.ChangeCount(), path)
			changes += doc.ChangeCount()
			continue
		}
		if err := os.WriteFile(path, doc.Content(), gradleFilePerms); err != nil {
			return fmt.Errorf("failed to write %s: %w", path, err)
		}
		clog.InfoContextf(ctx, "Successfully updated %s with %d change(s)", path, doc.ChangeCount())
		changes += doc.ChangeCount()
	}

	if newFilePath != "" {
		if err := writeNewManagedFile(ctx, cfg, newFilePath, newFileContent); err != nil {
			return err
		}
		changes++
	}

	if changes == 0 {
		clog.InfoContextf(ctx, "No Gradle changes needed: everything already at the requested versions")
	}
	return nil
}

// writeNewManagedFile creates a brand-new root settings script that hosts
// only the managed block, honouring dry-run and root-boundary checks.
func writeNewManagedFile(ctx context.Context, cfg *languages.UpdateConfig, path, content string) error {
	if err := pathutil.ValidatePathWithinRoot(cfg.RootDir, filepath.Dir(path)); err != nil {
		return fmt.Errorf("refusing to create %s: %w", path, err)
	}
	// A freshly created root settings script must not already exist as a
	// symlink: os.WriteFile would follow it and write through to its target,
	// potentially outside the project root. Discovery skips symlinks, so any
	// symlink at this path is unexpected - refuse it. (os.Lstat does not
	// follow the link.)
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkTarget, path)
	}
	if cfg.DryRun {
		clog.InfoContextf(ctx, "Dry run mode: would create %s with the managed block", path)
		return nil
	}
	if err := os.WriteFile(path, []byte(content), gradleFilePerms); err != nil {
		return fmt.Errorf("failed to create %s: %w", path, err)
	}
	clog.InfoContextf(ctx, "Created %s with the managed block", path)
	return nil
}

// injectManagedBlock queues the managed block (resolutionStrategy.force for
// version pins, dependencySubstitution for coordinate swaps) on the
// root settings script, or prepares a new root settings script when the
// project has none. The block runs from gradle.beforeProject so it applies
// before any project resolves a configuration. Returns the path and content of
// the new file to create, if any.
func (p *updatePlan) injectManagedBlock(ctx context.Context) (string, string, error) {
	if len(p.forced) == 0 && len(p.substitutions) == 0 {
		return "", "", nil
	}
	if root := p.model.rootSettingsFile(); root != nil {
		if err := root.EnsureManagedBlockWithConfigs(p.forced, p.substitutions, p.extraConfigs); err != nil {
			return "", "", fmt.Errorf("failed to update managed block in %s: %w", root.Path(), err)
		}
		clog.InfoContextf(ctx, "Pinning %d dependencies and %d substitutions via managed block in %s",
			len(p.forced), len(p.substitutions), root.Path())
		return "", "", nil
	}

	dsl := p.model.rootSettingsDSL()
	name := settingsGradleFile
	if dsl == gradlefile.Kotlin {
		name = settingsGradleKtsFile
	}
	content, err := gradlefile.NewSettingsFileContentWithConfigs(dsl, p.forced, p.substitutions, p.extraConfigs)
	if err != nil {
		return "", "", fmt.Errorf("failed to render managed block: %w", err)
	}
	path := filepath.Join(p.model.rootDir, name)
	clog.InfoContextf(ctx, "Pinning %d dependencies and %d substitutions via new root settings script %s",
		len(p.forced), len(p.substitutions), path)
	return path, content, nil
}

// document returns the parsed document for path, whichever kind it is.
func (m *projectModel) document(path string) document {
	if f, ok := m.builds[path]; ok {
		return f
	}
	if f, ok := m.settings[path]; ok {
		return f
	}
	if f, ok := m.props[path]; ok {
		return f
	}
	if f, ok := m.catalogs[path]; ok {
		return f
	}
	return nil
}
