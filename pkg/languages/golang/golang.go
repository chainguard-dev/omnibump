/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package golang implements omnibump support for Go projects.
// Ported from gobump with enhancements for the unified omnibump architecture.
package golang

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/omnibump/pkg/languages"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

var (
	// ErrGoModNotFound is returned when go.mod is not found in the specified directory.
	ErrGoModNotFound = errors.New("go.mod not found")

	// ErrUnexpectedGoListOutput is returned when go list output has unexpected format.
	ErrUnexpectedGoListOutput = errors.New("unexpected go list output")

	// ErrNonSemverResolvedVersion is returned when go list resolves a version that is not valid SemVer.
	ErrNonSemverResolvedVersion = errors.New("resolved version is not valid semver")
)

// Golang implements the Language interface for Go projects.
type Golang struct{}

// init registers Golang with the language registry.
func init() {
	languages.Register(&Golang{})
}

// Name returns the language identifier.
func (g *Golang) Name() string {
	return "go"
}

// Detect checks if Go manifest files exist in the directory.
func (g *Golang) Detect(ctx context.Context, dir string) (bool, error) {
	log := clog.FromContext(ctx)
	goModPath := filepath.Join(dir, "go.mod")
	_, err := os.Stat(goModPath)
	if err == nil {
		log.Debugf("Detected Go project at %s", dir)
		return true, nil
	}
	log.Debugf("No Go project detected at %s", dir)
	return false, nil
}

// GetManifestFiles returns Go manifest files.
func (g *Golang) GetManifestFiles() []string {
	return []string{"go.mod", "go.sum", "go.work"}
}

// SupportsAnalysis returns true since Go now has analysis capabilities.
func (g *Golang) SupportsAnalysis() bool {
	return true
}

// Update performs dependency updates on a Go project.
// If a go.work file is present, updates all modules in the workspace that contain the dependencies.
func (g *Golang) Update(ctx context.Context, cfg *languages.UpdateConfig) error {
	log := clog.FromContext(ctx)

	log.Infof("Updating Go project at: %s", cfg.RootDir)
	log.Debugf("Dependencies to update: %d", len(cfg.Dependencies))

	// Check for go.work file
	workPath := filepath.Join(cfg.RootDir, "go.work")
	if _, err := os.Stat(workPath); err == nil {
		log.Infof("Found go.work file, updating all workspace modules")
		return g.updateWorkspace(ctx, cfg, workPath)
	}

	// No workspace, update single module
	return g.updateSingleModule(ctx, cfg, cfg.RootDir)
}

// updateSingleModule updates a single Go module.
func (g *Golang) updateSingleModule(ctx context.Context, cfg *languages.UpdateConfig, moduleDir string) error {
	log := clog.FromContext(ctx)

	// Find go.mod
	goModPath := filepath.Join(moduleDir, "go.mod")
	if _, err := os.Stat(goModPath); os.IsNotExist(err) {
		return fmt.Errorf("%w in: %s", ErrGoModNotFound, moduleDir)
	}

	// Build update configuration
	updateCfg := &UpdateConfig{
		Modroot:         moduleDir,
		Tidy:            cfg.Tidy,
		ShowDiff:        cfg.ShowDiff,
		SkipInitialTidy: getOptionBool(cfg.Options, "skip-initial-tidy", false),
		TidyCompat:      getOptionString(cfg.Options, "tidy-compat", ""),
		GoVersion:       getOptionString(cfg.Options, "go-version", ""),
		ForceWork:       getOptionBool(cfg.Options, "work", false),
	}

	// Convert dependencies to Go-specific format
	packages := convertDependenciesToPackages(cfg.Dependencies)

	// Parse current go.mod to check existing versions
	modFile, _, err := ParseGoModfile(goModPath)
	if err != nil {
		return fmt.Errorf("failed to parse go.mod: %w", err)
	}

	// Resolve and filter packages that need updating
	packagesToUpdate, err := resolveAndFilterPackages(ctx, packages, modFile, moduleDir)
	if err != nil {
		return fmt.Errorf("failed to resolve package versions: %w", err)
	}

	if len(packagesToUpdate) == 0 {
		log.Infof("All packages are already up-to-date in %s", moduleDir)
		return nil
	}

	if cfg.DryRun {
		log.Infof("Dry run mode: not making actual changes")
		log.Infof("Would update %d packages in %s", len(packagesToUpdate), moduleDir)
		return nil
	}

	// Perform the update
	_, err = DoUpdate(ctx, packagesToUpdate, updateCfg)
	if err != nil {
		return fmt.Errorf("failed to update Go modules in %s: %w", moduleDir, err)
	}

	log.Infof("Successfully updated Go modules in %s", moduleDir)
	return nil
}

// updateWorkspace updates all modules in a Go workspace that contain the target dependencies.
// Only dependencies already present in each module's go.mod are passed to that module's update;
// packages absent from a sub-module are skipped rather than added, because workspace sub-modules
// manage their own dependency sets independently.
func (g *Golang) updateWorkspace(ctx context.Context, cfg *languages.UpdateConfig, workPath string) error {
	// Parse go.work file
	workFile, err := parseGoWork(workPath)
	if err != nil {
		return fmt.Errorf("failed to parse go.work: %w", err)
	}

	// Get all module paths from workspace
	modulePaths := getWorkspaceModulePaths(workFile)
	clog.InfoContextf(ctx, "Found %d modules in workspace", len(modulePaths))

	updatedCount := 0
	for _, modPath := range modulePaths {
		fullModPath := filepath.Join(cfg.RootDir, modPath)
		goModPath := filepath.Join(fullModPath, "go.mod")

		modFile, _, err := ParseGoModfile(goModPath)
		if err != nil {
			clog.WarnContextf(ctx, "Failed to parse %s: %v", goModPath, err)
			continue
		}

		// Only pass deps that are already present in this module's go.mod.
		moduleDeps := filterDepsForModule(cfg.Dependencies, modFile)
		if len(moduleDeps) == 0 {
			clog.DebugContextf(ctx, "Module %s has none of the target dependencies, skipping", modPath)
			continue
		}

		// filterDepsForModule drops any dep absent from this module's go.mod. That is
		// correct for require bumps (a bare require would be undone by go mod tidy), but
		// it also drops explicitly-requested replace pins for purely transitive modules
		// (present in no go.mod, only in the module graph). A replace directive survives
		// go mod tidy, so re-add such pins to modules that are already being updated so
		// the transitive dependency is actually pinned. See AUTO-954.
		moduleDeps = append(moduleDeps, absentReplacePins(cfg.Dependencies, modFile)...)

		clog.InfoContextf(ctx, "Updating module: %s", modPath)

		moduleCfg := &languages.UpdateConfig{
			RootDir:      fullModPath,
			Dependencies: moduleDeps,
			DryRun:       cfg.DryRun,
			Tidy:         cfg.Tidy,
			ShowDiff:     cfg.ShowDiff,
			Options:      cfg.Options,
		}

		if err := g.updateSingleModule(ctx, moduleCfg, fullModPath); err != nil {
			clog.ErrorContextf(ctx, "Failed to update module %s: %v", modPath, err)
			return fmt.Errorf("failed to update module %s: %w", modPath, err)
		}
		updatedCount++
	}

	if updatedCount == 0 {
		clog.InfoContextf(ctx, "None of the workspace modules contain the target dependencies")
		return nil
	}

	clog.InfoContextf(ctx, "Successfully updated %d modules in workspace", updatedCount)
	return nil
}

// modFilePresentSet returns the set of module paths declared in the go.mod as a
// require or replace directive (both the old and new path of a replace). Membership
// means the module is already managed here, which decides whether a dependency needs
// to be added or is already covered.
func modFilePresentSet(modFile *modfile.File) map[string]struct{} {
	present := make(map[string]struct{}, len(modFile.Require)+len(modFile.Replace)*2)
	for _, req := range modFile.Require {
		if req != nil {
			present[req.Mod.Path] = struct{}{}
		}
	}
	for _, repl := range modFile.Replace {
		if repl != nil {
			present[repl.Old.Path] = struct{}{}
			present[repl.New.Path] = struct{}{}
		}
	}
	return present
}

// depPresent reports whether dep is declared in present, matching on either its Name
// or (for cross-path replaces) its OldName.
func depPresent(present map[string]struct{}, dep languages.Dependency) bool {
	if _, ok := present[dep.Name]; ok {
		return true
	}
	if dep.OldName != "" {
		if _, ok := present[dep.OldName]; ok {
			return true
		}
	}
	return false
}

// filterDepsForModule returns only the dependencies already present in the given
// module's go.mod as require or replace directives. This prevents omnibump from
// adding packages to workspace sub-modules that don't already have them, which
// would be undone by go mod tidy and cause a verification failure.
func filterDepsForModule(deps []languages.Dependency, modFile *modfile.File) []languages.Dependency {
	present := modFilePresentSet(modFile)
	filtered := make([]languages.Dependency, 0, len(deps))
	for _, dep := range deps {
		if depPresent(present, dep) {
			filtered = append(filtered, dep)
		}
	}
	return filtered
}

// absentReplacePins returns the replace-type dependencies that filterDepsForModule
// dropped because they are absent from this module's go.mod (neither Name nor OldName
// appears in a require or replace directive). These are purely transitive modules that
// need a replace pin — for example a CVE bump that raises a transitive dependency which
// must be pinned back to a compatible version. Unlike a bare require, a replace
// directive survives go mod tidy, so adding one for a transitive module is safe and is
// exactly how the pin is meant to take effect. Only deps with Replace set are returned;
// absent require bumps stay filtered out (see AUTO-954).
func absentReplacePins(deps []languages.Dependency, modFile *modfile.File) []languages.Dependency {
	present := modFilePresentSet(modFile)
	var pins []languages.Dependency
	for _, dep := range deps {
		if dep.Replace && !depPresent(present, dep) {
			pins = append(pins, dep)
		}
	}
	return pins
}

// Validate checks if the updates were applied successfully.
func (g *Golang) Validate(ctx context.Context, cfg *languages.UpdateConfig) error {
	log := clog.FromContext(ctx)

	goModPath := filepath.Join(cfg.RootDir, "go.mod")

	// Parse the updated go.mod
	modFile, _, err := ParseGoModfile(goModPath)
	if err != nil {
		return fmt.Errorf("failed to parse updated go.mod: %w", err)
	}

	// Validate dependencies
	for _, dep := range cfg.Dependencies {
		version := getVersion(modFile, dep.Name)
		if version == "" {
			log.Warnf("Dependency %s@%s not found in go.mod after update; it may have been superseded by a major version upgrade", dep.Name, dep.Version)
			continue
		}

		// For Go, versions might not match exactly due to go.mod tidying
		// Just warn if version seems wrong
		if version != dep.Version {
			log.Debugf("Dependency %s: expected %s, got %s (may be normalized by go mod)",
				dep.Name, dep.Version, version)
		}
	}

	log.Infof("Validation completed successfully")
	return nil
}

// convertDependenciesToPackages converts unified dependencies to Go-specific packages.
func convertDependenciesToPackages(deps []languages.Dependency) map[string]*Package {
	packages := make(map[string]*Package)

	for i, dep := range deps {
		pkg := &Package{
			Name:    dep.Name,
			Version: dep.Version,
			Replace: dep.Replace,
			OldName: dep.OldName,
			Index:   i,
		}

		// Determine if this is a require or replace
		if dep.Replace {
			pkg.Replace = true
		}

		packages[dep.Name] = pkg
	}

	return packages
}

// getOptionString retrieves a string option from the options map.
func getOptionString(options map[string]any, key, defaultValue string) string {
	if val, ok := options[key]; ok {
		if strVal, ok := val.(string); ok {
			return strVal
		}
	}
	return defaultValue
}

// getOptionBool retrieves a boolean option from the options map.
func getOptionBool(options map[string]any, key string, defaultValue bool) bool {
	if val, ok := options[key]; ok {
		if boolVal, ok := val.(bool); ok {
			return boolVal
		}
	}
	return defaultValue
}

// hasReplaceDirective returns true if the go.mod has a replace directive with the
// given module path on the left (Old) side.
func hasReplaceDirective(modFile *modfile.File, packageName string) bool {
	for _, r := range modFile.Replace {
		if r.Old.Path == packageName {
			return true
		}
	}
	return false
}

// resolvePackageVersion returns the canonical version for a package. Version queries
// like @latest are resolved via go list. Concrete semver versions are also resolved
// to pick up the +incompatible suffix when needed, falling back to the provided version
// if the proxy is unavailable.
func resolvePackageVersion(ctx context.Context, name, version, modroot string) (string, error) {
	log := clog.FromContext(ctx)

	if isVersionQuery(version) {
		resolved, err := resolveVersionQuery(ctx, name, version, modroot)
		if err != nil {
			return "", fmt.Errorf("failed to resolve %s@%s: %w", name, version, err)
		}
		log.Infof("Resolved %s@%s to %s", name, version, resolved)
		return resolved, nil
	}

	if len(version) >= 2 && version[0] == 'v' && version[1] >= '0' && version[1] <= '9' {
		resolved, err := resolveVersionQuery(ctx, name, version, modroot)
		if err != nil {
			// Fall back to the provided version; appendIncompatibleIfNeeded handles the suffix.
			log.Debugf("Could not resolve canonical form of %s@%s, using as-is: %v", name, version, err)
			return version, nil
		}
		if resolved != version {
			log.Infof("Resolved %s@%s to canonical form %s", name, version, resolved)
		}
		return resolved, nil
	}

	return version, nil
}

// resolveAndFilterPackages resolves version queries like @latest and filters out packages that don't need updating.
func resolveAndFilterPackages(ctx context.Context, packages map[string]*Package, modFile *modfile.File, modroot string) (map[string]*Package, error) {
	log := clog.FromContext(ctx)
	filtered := make(map[string]*Package)

	mainModule := mainModulePath(modFile)

	for name, pkg := range packages {
		// Skip the main module — bumping a module as its own dependency is not allowed.
		if name == mainModule {
			log.Warnf("Skipping %s: it is the main module of this go.mod and cannot be bumped as a dependency", name)
			continue
		}

		resolvedVersion, err := resolvePackageVersion(ctx, name, pkg.Version, modroot)
		if err != nil {
			return nil, err
		}

		// For modules that don't use major version path suffixes (e.g., /v2, /v3), Go
		// requires the +incompatible suffix for versions with major > 1.
		resolvedVersion = appendIncompatibleIfNeeded(name, resolvedVersion)

		// Get current version from go.mod
		currentVersion := getVersion(modFile, name)

		if currentVersion == "" {
			// The module is absent from go.mod, but another dependency may still
			// select it in the module graph. "go get mod@requested" at a lower
			// version would lower it and every module that requires the newer
			// version, so compare with the build list first. A module that is not
			// in the build list cannot be compiled in; keep the existing add.
			if !pkg.Force {
				if graphVersion, ok := graphNewerVersion(ctx, modFile, modroot, name, resolvedVersion); ok {
					log.Warnf("Package %s is at %s in the module graph which is newer than requested %s, skipping", name, graphVersion, resolvedVersion)
					continue
				}
			}
			// Package doesn't exist in go.mod, add it
			pkg.Version = resolvedVersion
			filtered[name] = pkg
			log.Infof("Package %s not found in go.mod, will add at %s", name, resolvedVersion)
			continue
		}

		// Skip packages that are pinned via a replace directive unless the caller
		// explicitly requested a replace update (pkg.Replace == true). Replace-pinned
		// packages must be updated through --replaces, not --deps, because only
		// updating the require directive leaves the replace pin in place.
		if !pkg.Replace && hasReplaceDirective(modFile, name) {
			log.Warnf("Package %s is pinned via a replace directive — skipping. Use --replaces %s=%s@%s to update the pin.", name, name, name, resolvedVersion)
			continue
		}

		// Compare versions using semver
		if semver.IsValid(currentVersion) && semver.IsValid(resolvedVersion) {
			cmp := semver.Compare(currentVersion, resolvedVersion)
			if cmp == 0 {
				// A replace dep without an existing replace directive must still be
				// included: its purpose is to create the pin, not change the version.
				// go get can upgrade a bare require past the pinned version, so the
				// replace directive must be written before go get runs.
				// hasReplaceDirective matches on Old.Path, which equals pkg.OldName
				// (not name/New.Path) for cross-path replaces.
				if !pkg.Replace || hasReplaceDirective(modFile, pkg.OldName) {
					log.Debugf("Package %s is already at %s, skipping", name, currentVersion)
					continue
				}
			} else if cmp > 0 {
				log.Warnf("Package %s is at %s which is newer than requested %s, skipping", name, currentVersion, resolvedVersion)
				continue
			}
		}

		// Update to resolved version
		pkg.Version = resolvedVersion
		filtered[name] = pkg
		log.Infof("Will update %s from %s to %s", name, currentVersion, resolvedVersion)
	}

	checkMissingTransitiveDeps(ctx, filtered, modFile)

	return filtered, nil
}

// DetectCoUpdates analyzes the requested package updates against the current go.mod
// and returns the set of additional co-updates required (transitive requirements,
// version-group siblings) along with API compatibility alerts (mapping each affected
// package to a recommended minimum compatible version, or empty string when no
// concrete version could be determined).
func DetectCoUpdates(ctx context.Context, packagesToUpdate map[string]string, modFile *modfile.File) (map[string]MissingDependency, map[string]string) {
	log := clog.FromContext(ctx)

	// Snapshot the input so callers can pass the same map without aliasing concerns.
	packagesBeingUpdated := make(map[string]string, len(packagesToUpdate))
	for name, ver := range packagesToUpdate {
		packagesBeingUpdated[name] = ver
	}

	allMissingDeps := make(map[string]MissingDependency, len(packagesToUpdate))
	apiCompatibilityAlerts := make(map[string]string, len(packagesToUpdate))

	// Skip the module currently being built — it cannot be bumped as its own dependency.
	// For example, when analyzing the coredns source directory, github.com/coredns/coredns
	// is the main module and cannot appear as a co-update recommendation.
	mainModule := mainModulePath(modFile)

	// Cache go.mod files to reduce HTTP requests across packages.
	cache := newGoModCache()

	// Pre-fetch all dependencies in one batch to minimize HTTP calls.
	// For 50 dependencies and 10 package updates: 50 calls total instead of up to 500.
	preFetchDependencies(ctx, modFile, cache)

	for name, version := range packagesToUpdate {
		// Recommend updating all packages in the same release group (e.g. all otel/*)
		// to preserve internal API compatibility, including any that have drifted behind.
		currentVer := getVersion(modFile, name)
		for _, groupPkg := range FindVersionGroupPackages(name, currentVer, modFile) {
			if _, alreadyUpdating := packagesBeingUpdated[groupPkg]; alreadyUpdating {
				continue
			}
			if groupPkg == mainModule {
				log.Infof("Skipping %s as co-update: it is the main module of this go.mod", groupPkg)
				continue
			}
			groupCurrentVer := getVersion(modFile, groupPkg)
			targetVer := version
			reason := fmt.Sprintf("version group with %s (both at %s)", name, currentVer)
			if semver.Major(groupCurrentVer) != semver.Major(version) {
				// Cross-major family member (e.g. otel/exporters/prometheus on v0.x while
				// core otel is v1.x). The family root (e.g. go.opentelemetry.io/otel) is
				// what the exporter requires directly — not otel/sdk specifically.
				familyRoot := moduleFamilyPrefix(name)
				targetVer = FindMinCompatibleVersion(ctx, groupPkg, groupCurrentVer, familyRoot, version, cache)
				if targetVer == "" {
					log.Debugf("No compatible version found for cross-major family member %s (requires %s@%s)", groupPkg, familyRoot, version)
					continue
				}
				reason = fmt.Sprintf("cross-major ecosystem package: %s requires %s@%s", groupPkg, familyRoot, version)
				log.Infof("Found cross-major co-update: %s@%s", groupPkg, targetVer)
			} else if _, inCache := cache.get(groupPkg, targetVer); !inCache {
				// Some families share a path prefix but release independently
				// (e.g. golang.org/x/net and golang.org/x/oauth2), so the primary
				// package's new version may not yet exist for all siblings.
				mf, err := fetchGoModForPackage(ctx, groupPkg, targetVer)
				if err != nil {
					log.Debugf("Skipping co-update for %s@%s: version not available on proxy: %v", groupPkg, targetVer, err)
					continue
				}
				cache.set(groupPkg, targetVer, mf)
			}
			allMissingDeps[groupPkg] = MissingDependency{
				Package:         groupPkg,
				RequiredVersion: targetVer,
				CurrentVersion:  groupCurrentVer,
				Reason:          reason,
			}
		}

		missingDeps, err := CheckTransitiveRequirements(ctx, name, version, modFile)
		if err != nil {
			log.Warnf("Could not check transitive requirements for %s@%s: %v", name, version, err)
			continue
		}
		collectMissingDeps(ctx, missingDeps, packagesBeingUpdated, allMissingDeps)

		// Check for API compatibility issues using the shared cache.
		apiIssues, err := CheckAPICompatibilityWithCache(ctx, name, version, modFile, cache)
		if err != nil {
			log.Debugf("Could not check API compatibility for %s@%s: %v", name, version, err)
			continue
		}
		for _, issue := range apiIssues {
			apiCompatibilityAlerts[issue.Package] = issue.RequiredVersion
			log.Infof("API compatibility alert for %s", issue.Package)
		}
	}

	// Remove the main module from any co-updates that slipped through transitive checks.
	if mainModule != "" {
		if _, found := allMissingDeps[mainModule]; found {
			log.Infof("Skipping %s as co-update: it is the main module of this go.mod", mainModule)
			delete(allMissingDeps, mainModule)
		}
	}

	// Second pass: run API compat checks for each discovered co-update.
	// This catches packages that import a co-updated dep (e.g. otelgrpc importing otel)
	// and may break when that dep's API changes.
	runCoUpdateAPICompatChecks(ctx, allMissingDeps, packagesBeingUpdated, modFile, cache, apiCompatibilityAlerts)

	return allMissingDeps, apiCompatibilityAlerts
}

// checkMissingTransitiveDeps checks all packages being updated for transitive dependency
// requirements not satisfied by the current go.mod, and logs a warning with co-update
// recommendations if any are found.
func checkMissingTransitiveDeps(ctx context.Context, filtered map[string]*Package, modFile *modfile.File) {
	log := clog.FromContext(ctx)

	packagesToUpdate := make(map[string]string, len(filtered))
	for name, pkg := range filtered {
		packagesToUpdate[name] = pkg.Version
	}

	allMissingDeps, apiCompatibilityAlerts := DetectCoUpdates(ctx, packagesToUpdate, modFile)

	if len(allMissingDeps) == 0 && len(apiCompatibilityAlerts) == 0 {
		return
	}

	var msg strings.Builder

	fmt.Fprintf(&msg, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n")

	// Show required co-updates as an aligned table.
	if len(allMissingDeps) > 0 {
		maxLen := 0
		for _, dep := range allMissingDeps {
			if len(dep.Package) > maxLen {
				maxLen = len(dep.Package)
			}
		}
		keys := make([]string, 0, len(allMissingDeps))
		for k := range allMissingDeps {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(&msg, "REQUIRED CO-UPDATES\n")
		for _, k := range keys {
			dep := allMissingDeps[k]
			fmt.Fprintf(&msg, "  %-*s  %s → >=%s\n", maxLen, dep.Package, dep.CurrentVersion, dep.RequiredVersion)
		}
		fmt.Fprintf(&msg, "\n")
	}

	// Show API compatibility alerts as an aligned table.
	if len(apiCompatibilityAlerts) > 0 {
		maxLen := 0
		for pkg := range apiCompatibilityAlerts {
			if len(pkg) > maxLen {
				maxLen = len(pkg)
			}
		}
		keys := make([]string, 0, len(apiCompatibilityAlerts))
		for k := range apiCompatibilityAlerts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(&msg, "API COMPATIBILITY ALERTS\n")
		for _, pkg := range keys {
			currentVer := getVersion(modFile, pkg)
			recommendedVer := apiCompatibilityAlerts[pkg]
			if recommendedVer != "" && recommendedVer != currentVer {
				fmt.Fprintf(&msg, "  %-*s  %s → >=%s\n", maxLen, pkg, currentVer, recommendedVer)
			} else {
				fmt.Fprintf(&msg, "  %-*s  %s (verify manually)\n", maxLen, pkg, currentVer)
			}
		}
		fmt.Fprintf(&msg, "\n")
	}

	if len(allMissingDeps) > 0 {
		fmt.Fprintf(&msg, "SUGGESTED UPDATE COMMAND\n\n")
		fmt.Fprintf(&msg, "%s", buildSuggestedCommand(filtered, allMissingDeps, apiCompatibilityAlerts, modFile))
		fmt.Fprintf(&msg, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
	}
	log.Warnf("%s", msg.String())
}

// runCoUpdateAPICompatChecks runs API compatibility checks for each discovered co-update,
// recording any required minimum versions in apiCompatibilityAlerts. Packages already in
// packagesBeingUpdated are skipped to avoid redundant checks.
func runCoUpdateAPICompatChecks(
	ctx context.Context,
	allMissingDeps map[string]MissingDependency,
	packagesBeingUpdated map[string]string,
	modFile *modfile.File,
	cache goModCache,
	apiCompatibilityAlerts map[string]string,
) {
	log := clog.FromContext(ctx)
	for _, dep := range allMissingDeps {
		if _, isBeingUpdated := packagesBeingUpdated[dep.Package]; isBeingUpdated {
			continue
		}
		apiIssues, err := CheckAPICompatibilityWithCache(ctx, dep.Package, dep.RequiredVersion, modFile, cache)
		if err != nil {
			log.Debugf("Could not check API compatibility for co-update %s@%s: %v", dep.Package, dep.RequiredVersion, err)
			continue
		}
		for _, issue := range apiIssues {
			apiCompatibilityAlerts[issue.Package] = issue.RequiredVersion
		}
	}
}

// mainModulePath returns the module path declared in the go.mod, or empty string if absent.
func mainModulePath(modFile *modfile.File) string {
	if modFile.Module != nil {
		return modFile.Module.Mod.Path
	}
	return ""
}

// buildSuggestedCommand builds the omnibump --packages "..." command string.
// It merges filtered packages and missing transitive deps, keeping the highest
// version per module path so each package appears exactly once.
func buildSuggestedCommand(filtered map[string]*Package, allMissingDeps map[string]MissingDependency, apiAlerts map[string]string, modFile *modfile.File) string {
	merged := make(map[string]string, len(filtered)+len(allMissingDeps))
	for name, pkg := range filtered {
		merged[name] = pkg.Version
	}
	for _, dep := range allMissingDeps {
		if cur, ok := merged[dep.Package]; ok {
			// If the current entry is non-semver (e.g. a commit hash) and the
			// transitive requirement is real semver, prefer the semver version.
			if !semver.IsValid(cur) && semver.IsValid(dep.RequiredVersion) {
				merged[dep.Package] = dep.RequiredVersion
			} else if semver.IsValid(dep.RequiredVersion) && semver.IsValid(cur) &&
				semver.Compare(dep.RequiredVersion, cur) > 0 {
				merged[dep.Package] = dep.RequiredVersion
			}
		} else {
			merged[dep.Package] = dep.RequiredVersion
		}
	}
	for pkg, recommendedVer := range apiAlerts {
		if _, exists := merged[pkg]; !exists {
			if semver.IsValid(recommendedVer) {
				merged[pkg] = recommendedVer
			} else {
				// No concrete version found; fall back to current version.
				if v := getVersion(modFile, pkg); v != "" {
					merged[pkg] = v
				}
			}
		}
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var sb strings.Builder
	fmt.Fprintf(&sb, "omnibump --packages \"\n")
	for _, name := range keys {
		fmt.Fprintf(&sb, "  %s@%s\n", name, merged[name])
	}
	fmt.Fprintf(&sb, "\"\n\n")
	return sb.String()
}

// collectMissingDeps adds missing transitive dependencies to allMissingDeps,
// skipping any that are already satisfied by the current update set.
func collectMissingDeps(ctx context.Context, missingDeps []MissingDependency, packagesBeingUpdated map[string]string, allMissingDeps map[string]MissingDependency) {
	log := clog.FromContext(ctx)
	for _, dep := range missingDeps {
		if targetVer, beingUpdated := packagesBeingUpdated[dep.Package]; beingUpdated {
			if semver.IsValid(targetVer) && semver.IsValid(dep.RequiredVersion) {
				if semver.Compare(targetVer, dep.RequiredVersion) >= 0 {
					log.Debugf("Dependency %s requirement satisfied by update to %s", dep.Package, targetVer)
					continue
				}
			}
		}
		if existing, exists := allMissingDeps[dep.Package]; exists {
			if semver.IsValid(dep.RequiredVersion) && semver.IsValid(existing.RequiredVersion) {
				if semver.Compare(dep.RequiredVersion, existing.RequiredVersion) > 0 {
					allMissingDeps[dep.Package] = dep
				}
			}
		} else {
			allMissingDeps[dep.Package] = dep
		}
	}
}

// appendIncompatibleIfNeeded adds the +incompatible suffix when a module path does not
// use major version path suffixes (e.g., /v2, /v3) but the version's major is greater
// than v1. This is required by go.mod for pre-module-era packages.
func appendIncompatibleIfNeeded(modulePath, version string) string {
	if !semver.IsValid(version) {
		return version
	}
	if strings.HasSuffix(version, "+incompatible") {
		return version
	}
	major := semver.Major(version)
	if major == "v0" || major == "v1" {
		return version
	}
	// SplitPathVersion returns the major version suffix (e.g. "/v2") if present.
	_, pathMajor, _ := module.SplitPathVersion(modulePath)
	if pathMajor != "" {
		return version
	}
	return version + "+incompatible"
}

// isVersionQuery checks if a version string is a query (like @latest, @upgrade, @patch).
func isVersionQuery(version string) bool {
	queries := []string{"latest", "upgrade", "patch"}
	return slices.Contains(queries, version)
}

// resolveListCommand builds the commander for "go list -m" version queries.
// Overridable in tests to avoid external network calls.
var resolveListCommand = func(ctx context.Context, modroot, query string) commander {
	//nolint:gosec // G204: query is validated by the caller before this is invoked
	cmd := exec.CommandContext(ctx, "go", "list", "-m", query)
	cmd.Dir = modroot
	// Disable workspace mode and override vendor mode to allow querying.
	// GOWORK=off is required when a go.work file exists in the tree.
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	return cmd
}

// resolveGraphVersionCommand builds the commander for "go list -m -f {{.Version}} <mod>".
// It reads the version the module graph selects for a module. Overridable in tests.
var resolveGraphVersionCommand = func(ctx context.Context, modroot, modulePath string) commander {
	//nolint:gosec // G204: modulePath is validated by the caller before this is invoked
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Version}}", modulePath)
	cmd.Dir = modroot
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	return cmd
}

// buildListVersion returns the version that the module build list selects for
// modulePath. It returns false when the module is not in the build list or the
// lookup fails (for example outside a Go module).
func buildListVersion(ctx context.Context, modroot, modulePath string) (string, bool) {
	if err := module.CheckPath(modulePath); err != nil {
		return "", false
	}
	output, err := resolveGraphVersionCommand(ctx, modroot, modulePath).CombinedOutput()
	if err != nil {
		return "", false
	}
	version := strings.TrimSpace(string(output))
	if !semver.IsValid(version) {
		return "", false
	}
	return version, true
}

// graphNewerVersion reports whether name is absent from go.mod but selected by
// the module graph at the requested version or higher, and returns that version.
// Requesting a lower version would downgrade the graph. Modules already in
// go.mod are handled by CheckPackageValues and the replace checks.
func graphNewerVersion(ctx context.Context, modFile *modfile.File, modroot, name, requested string) (string, bool) {
	if !semver.IsValid(requested) || getVersion(modFile, name) != "" {
		return "", false
	}
	graphVersion, ok := buildListVersion(ctx, modroot, name)
	if !ok || semver.Compare(graphVersion, requested) < 0 {
		return "", false
	}
	return graphVersion, true
}

// resolveVersionQuery resolves a version query to an actual version using go list.
func resolveVersionQuery(ctx context.Context, modulePath, query, modroot string) (string, error) {
	// Validate module path before passing to command.
	if err := module.CheckPath(modulePath); err != nil {
		return "", fmt.Errorf("invalid module path %q: %w", modulePath, err)
	}
	// Validate version query before passing to command.
	if err := validateVersionQuery(query); err != nil {
		return "", fmt.Errorf("invalid version query: %w", err)
	}

	output, err := resolveListCommand(ctx, modroot, fmt.Sprintf("%s@%s", modulePath, query)).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go list failed: %w, output: %s", err, strings.TrimSpace(string(output)))
	}

	return parseGoListModuleVersion(string(output), modulePath)
}

// parseGoListModuleVersion extracts modulePath's resolved version from "go list -m"
// output by finding the "<module> <version>" result line. Lines whose first field is
// not modulePath are skipped — this drops "go:" progress/diagnostic output (e.g.
// "go: downloading ...", "go: finding ...") that CombinedOutput merges in from stderr
// on a cold module cache. Non-SemVer versions are rejected so download-progress tokens
// like "downloading" never reach go.mod.
func parseGoListModuleVersion(output, modulePath string) (string, error) {
	for _, line := range strings.Split(output, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 || parts[0] != modulePath {
			continue
		}
		if !semver.IsValid(parts[1]) {
			return "", fmt.Errorf("%w: %q for %s", ErrNonSemverResolvedVersion, parts[1], modulePath)
		}
		return parts[1], nil
	}
	return "", fmt.Errorf("%w: %s", ErrUnexpectedGoListOutput, output)
}
