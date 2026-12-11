/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package rust

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/omnibump/pkg/languages/rust/revdep"
)

// indexFetch returns every published version of a crate with its dependency
// requirements, as recorded in the crates.io sparse index.
type indexFetch func(ctx context.Context, name string) ([]revdep.IndexVersion, error)

// newIndexFetch returns an indexFetch backed by the crates.io sparse index (or the
// stub cratesIndexBaseURL points at in tests), caching per crate for its lifetime.
func newIndexFetch() indexFetch {
	return revdep.NewClient(cratesIndexBaseURL+"/", indexHTTPClient).Fetch
}

// prerequisite is a crate that must be raised to `to` before another crate can
// be landed, because the new version of that crate requires `req` and no locked
// version of the prerequisite satisfies it.
type prerequisite struct {
	crate string
	from  string // the locked version that fails req
	to    string // the lowest published version in from's SemVer line that satisfies req
	req   string
}

// spec returns the precise "name@from=to" target that lands the prerequisite at
// exactly its minimum version.
func (p prerequisite) spec() string {
	return p.crate + "@" + p.from + "=" + p.to
}

// findPrerequisites returns the dependencies of crate `name` that must be raised
// before it can move from version `from` to `to`.
//
// The reverse-dependency plan only looks at the crates that depend on the target;
// it never looks at what the new target version itself requires. When a manifest
// pins one of those requirements exactly (regex-syntax = "=0.8.11") and the new
// target needs more (regex-automata 0.4.19 requires regex-syntax ^0.8.12), the
// target's `cargo update` fails. This finds such requirements from the index so
// they can be landed first, making the result independent of the order the caller
// listed the crates in.
//
// A dependency is considered when the target's current lock entry lists it (so an
// optional dependency counts only when a feature activates it) or when it is not
// optional. Dev-dependencies never affect resolution of a dependent and are
// skipped. A requirement is a conflict only when no locked version satisfies it
// AND a locked version shares the requirement's SemVer line: cargo can lock only
// one version per compatible line, so that instance must move. A requirement on a
// line that is not locked is added alongside by cargo and needs nothing here.
func findPrerequisites(ctx context.Context, fetch indexFetch, locked []CargoPackage, name, from, to string) ([]prerequisite, error) {
	target, err := revdep.ParseVersion(to)
	if err != nil {
		return nil, nil //nolint:nilerr // a non-SemVer target has no comparable requirements; nothing to pre-raise
	}

	versions, err := fetch(ctx, name)
	if err != nil {
		if errors.Is(err, revdep.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading index entry for %s: %w", name, err)
	}
	var record *revdep.IndexVersion
	for i := range versions {
		if v, perr := revdep.ParseVersion(versions[i].Vers); perr == nil && v.Compare(target) == 0 {
			record = &versions[i]
			break
		}
	}
	if record == nil {
		return nil, nil
	}

	// The target's current lock entry says which dependencies are active (and at
	// which version, when a dependency is locked more than once).
	active := map[string]string{}
	for _, p := range locked {
		if p.Name != name || p.Version != from {
			continue
		}
		for _, id := range p.Dependencies {
			if dep, ver, ok := strings.Cut(id, "@"); ok {
				active[dep] = ver
			}
		}
	}

	var out []prerequisite
	seen := map[string]bool{}
	for _, dep := range record.Deps {
		if dep.Kind == "dev" {
			continue
		}
		crate := dep.CrateName()
		if _, ok := active[crate]; !ok && dep.Optional {
			continue
		}
		if seen[crate] {
			continue
		}
		req, rerr := revdep.ParseRequirement(dep.Req)
		if rerr != nil {
			continue
		}
		present := lockedVersionsOf(locked, crate)
		if len(present) == 0 || anyMatches(req, present) {
			continue
		}

		// Raise the locked instance in the requirement's line to the lowest
		// published version that satisfies it.
		minVer, ok, ferr := minSatisfying(ctx, fetch, crate, req)
		if ferr != nil {
			return nil, ferr
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s %s requires %s %s, which no published version satisfies",
				ErrNoCompatibleVersion, name, to, crate, dep.Req)
		}
		cur := inLineVersion(minVer, present)
		if cur == "" || !isDowngrade(minVer, cur) {
			// Not locked in that line (cargo adds it alongside), or the locked
			// instance is already at or above it.
			continue
		}
		seen[crate] = true
		out = append(out, prerequisite{crate: crate, from: cur, to: minVer, req: dep.Req})
	}
	return out, nil
}

// anyMatches reports whether any of the given versions satisfies req.
func anyMatches(req revdep.Requirement, versions []string) bool {
	for _, s := range versions {
		if v, err := revdep.ParseVersion(s); err == nil && req.Matches(v) {
			return true
		}
	}
	return false
}

// minSatisfying returns the lowest non-yanked published version of crate that
// satisfies req.
func minSatisfying(ctx context.Context, fetch indexFetch, crate string, req revdep.Requirement) (string, bool, error) {
	versions, err := fetch(ctx, crate)
	if err != nil {
		return "", false, fmt.Errorf("reading index entry for %s: %w", crate, err)
	}
	var best *revdep.Version
	for _, iv := range versions {
		if iv.Yanked {
			continue
		}
		v, perr := revdep.ParseVersion(iv.Vers)
		if perr != nil || !req.Matches(v) {
			continue
		}
		if best == nil || v.Compare(*best) < 0 {
			vv := v
			best = &vv
		}
	}
	if best == nil {
		return "", false, nil
	}
	return best.String(), true, nil
}

// visitingKey tracks the crates whose upgrade is in progress up the prerequisite
// recursion, so a dependency cycle cannot recurse forever.
type visitingKey struct{}

func visitingFrom(ctx context.Context) map[string]bool {
	if m, ok := ctx.Value(visitingKey{}).(map[string]bool); ok {
		return m
	}
	return nil
}

// withVisiting returns a context that marks name as being upgraded.
func withVisiting(ctx context.Context, name string) context.Context {
	prev := visitingFrom(ctx)
	next := make(map[string]bool, len(prev)+1)
	for k := range prev {
		next[k] = true
	}
	next[name] = true
	return context.WithValue(ctx, visitingKey{}, next)
}

// landPrerequisites raises every dependency that crate `name` needs at version
// `to` but that is held below it by the lock (typically by an exact `=` pin in a
// manifest), before name itself is landed. Each prerequisite is landed through the
// same reverse-dependency path, so its own pins are widened and its own
// prerequisites are raised first. It reports whether any prerequisite was landed
// (so the caller re-reads the lock) and whether any of those upgrades was
// SemVer-breaking.
func landPrerequisites(ctx context.Context, cargoRoot, name, from, to string) (landed, broke bool, err error) {
	log := clog.FromContext(ctx)
	if from == "" || from == to {
		return false, false, nil
	}
	locked, err := GetCurrentPackages(ctx, cargoRoot)
	if err != nil {
		return false, false, err
	}
	prereqs, err := findPrerequisites(ctx, newIndexFetch(), locked, name, from, to)
	if err != nil {
		return false, false, err
	}

	ctx = withVisiting(ctx, name)
	visiting := visitingFrom(ctx)
	for _, p := range prereqs {
		if visiting[p.crate] {
			log.Warnf("%s %s requires %s %s, but %s is already being upgraded; not raising it again", name, to, p.crate, p.req, p.crate)
			continue
		}
		log.Infof("%s %s requires %s %s; raising %s from %s to %s first", name, to, p.crate, p.req, p.crate, p.from, p.to)
		b, err := upgradeReverseDependencies(ctx, cargoRoot, p.spec())
		if err != nil {
			return false, false, fmt.Errorf("raising %s to %s (required by %s %s): %w", p.crate, p.to, name, to, err)
		}
		landed = true
		broke = broke || b
	}
	return landed, broke, nil
}

// landTargetPrerequisites raises anything the target's new version requires but
// the lock holds below it (e.g. regex-automata 0.4.19 needs regex-syntax ^0.8.12
// while a manifest pins regex-syntax = "=0.8.11"). The reverse-dependency plan only
// widens the target's dependents, so without this the target's `cargo update` would
// fail unless the caller happened to list the prerequisite first. It returns the
// target's locked versions, re-read if anything was landed.
func landTargetPrerequisites(ctx context.Context, cargoRoot string, t target, floor string, present []string) ([]string, bool, error) {
	fromLine := floor
	if t.isPrecise {
		fromLine = t.version
	}
	from := inLineVersion(fromLine, present)
	if from == "" {
		from = maxVersion(present)
	}
	landed, broke, err := landPrerequisites(ctx, cargoRoot, t.name, from, floor)
	if err != nil || !landed {
		return present, broke, err
	}
	present, err = presentVersions(ctx, cargoRoot, t.name)
	return present, broke, err
}

// landBoundaryPrerequisites raises anything a boundary crate's new version requires
// but the lock holds below it, before the boundary is pinned. The target's own
// prerequisites were landed by landTargetPrerequisites, so a boundary that is the
// target is skipped. It returns the lock, re-read if anything was landed.
func landBoundaryPrerequisites(ctx context.Context, cargoRoot string, t target, b revdep.Boundary, locked []CargoPackage) ([]CargoPackage, bool, error) {
	if b.Crate == t.name {
		return locked, false, nil
	}
	from := inLineVersion(b.To, lockedVersionsOf(locked, b.Crate))
	if from == "" {
		from = b.From
	}
	landed, broke, err := landPrerequisites(ctx, cargoRoot, b.Crate, from, b.To)
	if err != nil || !landed {
		return locked, broke, err
	}
	locked, err = GetCurrentPackages(ctx, cargoRoot)
	return locked, broke, err
}
