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

// indexClientKey carries one crates.io index client through a DoUpdate run, so
// its per-crate cache is shared by every prerequisite check and reverse-dependency
// plan in the run instead of refetching the same index entries.
type indexClientKey struct{}

// withIndexClient returns a context carrying a fresh index client for one run.
func withIndexClient(ctx context.Context) context.Context {
	return context.WithValue(ctx, indexClientKey{}, newIndexClient())
}

// indexClientFrom returns the run's index client, or a new one when the context
// carries none (a direct call outside DoUpdate).
func indexClientFrom(ctx context.Context) *revdep.Client {
	if c, ok := ctx.Value(indexClientKey{}).(*revdep.Client); ok {
		return c
	}
	return newIndexClient()
}

// newIndexClient returns a client for the crates.io sparse index (or the stub
// cratesIndexBaseURL points at in tests).
func newIndexClient() *revdep.Client {
	return revdep.NewClient(cratesIndexBaseURL+"/", indexHTTPClient)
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

	// The target's current lock entry says which dependencies are active. When that
	// entry is gone (an earlier manifest edit re-resolved the lock), activation is
	// unknown, so optional dependencies are treated as active: raising one that is
	// not needed is harmless, while skipping one that is needed fails the update.
	active, fromLocked := activeDependencies(locked, name, from)

	// Group the requirements per local dependency name: a dependency can be listed
	// more than once (as a normal and a build dependency, or under several
	// [target.'cfg(..)'] tables), and the locked version must satisfy all of them.
	// A rename (`bytes_05 = { package = "bytes", ... }`) is its own locked instance,
	// usually on another SemVer line, so it is a separate group, as in
	// revdep.MinVersionRequiring.
	type reqGroup struct {
		crate string
		reqs  []revdep.Requirement
		text  []string
	}
	var order []string
	groups := map[string]*reqGroup{}
	for _, dep := range record.Deps {
		if dep.Kind == "dev" {
			continue
		}
		crate := dep.CrateName()
		if !active[crate] && dep.Optional && fromLocked {
			continue
		}
		req, rerr := revdep.ParseRequirement(dep.Req)
		if rerr != nil {
			continue
		}
		g, ok := groups[dep.Name]
		if !ok {
			g = &reqGroup{crate: crate}
			groups[dep.Name] = g
			order = append(order, dep.Name)
		}
		g.reqs = append(g.reqs, req)
		g.text = append(g.text, dep.Req)
	}

	var out []prerequisite
	for _, key := range order {
		g := groups[key]
		crate := g.crate
		present := lockedVersionsOf(locked, crate)
		if len(present) == 0 || anyMatches(g.reqs, present) {
			continue
		}
		joined := strings.Join(g.text, ", ")

		// Raise the locked instance in the requirements' line to the lowest
		// published version that satisfies all of them.
		minVer, ok, ferr := minSatisfying(ctx, fetch, crate, g.reqs)
		if ferr != nil {
			return nil, ferr
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s %s requires %s %s, which no published version satisfies",
				ErrNoCompatibleVersion, name, to, crate, joined)
		}
		cur := inLineVersion(minVer, present)
		if cur == "" || !isDowngrade(minVer, cur) {
			// Not locked in that line (cargo adds it alongside), or the locked
			// instance is already at or above it.
			continue
		}
		out = append(out, prerequisite{crate: crate, from: cur, to: minVer, req: joined})
	}
	return out, nil
}

// activeDependencies returns the dependency names listed by the lock entry for
// name@version, and whether that entry exists.
func activeDependencies(locked []CargoPackage, name, version string) (map[string]bool, bool) {
	active := map[string]bool{}
	found := false
	for _, p := range locked {
		if p.Name != name || p.Version != version {
			continue
		}
		found = true
		for _, id := range p.Dependencies {
			if dep, _, ok := strings.Cut(id, "@"); ok {
				active[dep] = true
			}
		}
	}
	return active, found
}

// matchesAll reports whether v satisfies every requirement.
func matchesAll(reqs []revdep.Requirement, v revdep.Version) bool {
	for _, r := range reqs {
		if !r.Matches(v) {
			return false
		}
	}
	return true
}

// anyMatches reports whether any of the given versions satisfies every
// requirement.
func anyMatches(reqs []revdep.Requirement, versions []string) bool {
	for _, s := range versions {
		if v, err := revdep.ParseVersion(s); err == nil && matchesAll(reqs, v) {
			return true
		}
	}
	return false
}

// minSatisfying returns the lowest non-yanked published version of crate that
// satisfies every requirement.
func minSatisfying(ctx context.Context, fetch indexFetch, crate string, reqs []revdep.Requirement) (string, bool, error) {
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
		if perr != nil || !matchesAll(reqs, v) {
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
	prereqs, err := findPrerequisites(ctx, indexClientFrom(ctx).Fetch, locked, name, from, to)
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

// preparedTarget is the state upgradeReverseDependencies plans against, after the
// target's prerequisites have landed.
type preparedTarget struct {
	present  []string // the target's locked versions, re-read if prerequisites moved the lock
	treeText string   // the target's inverted dependency tree
	broke    bool     // a prerequisite upgrade was SemVer-breaking
	done     bool     // nothing left to plan: prerequisites already landed the target
	// pinnedDirectly: the tree cannot see the target, so it was pinned in the lock
	// directly (no dependents to widen); nothing left to plan.
	pinnedDirectly bool
}

// prepareTarget fetches the target's inverted tree and raises anything the
// target's new version requires but the lock holds below it (e.g. regex-automata
// 0.4.19 needs regex-syntax ^0.8.12 while a manifest pins regex-syntax =
// "=0.8.11"). The reverse-dependency plan only widens the target's dependents, so
// without this the target's `cargo update` would fail unless the caller happened
// to list the prerequisite first.
//
// A crate the tree cannot see (ErrCrateNotActivated, e.g. a cfg(windows)-only
// dependency) has no dependents to widen and is pinned directly. Such a bump must
// never abort the run, so its prerequisites are best-effort there: a failure is
// rolled back and logged, and the direct pin is still attempted.
//
// Landing prerequisites can move the target itself (a prerequisite's plan may pin
// it as a boundary), so afterwards the skip is re-checked and the tree re-fetched
// against the refreshed lock.
func prepareTarget(ctx context.Context, cargoRoot string, t target, floor string, present []string) (preparedTarget, error) {
	log := clog.FromContext(ctx)
	p := preparedTarget{present: present}

	treeText, err := targetTree(ctx, cargoRoot, t, present)
	if errors.Is(err, ErrCrateNotActivated) {
		p.present = landInactivePrerequisites(ctx, cargoRoot, t, floor, present)
		pinLockedDependency(ctx, cargoRoot, t, floor, p.present)
		p.pinnedDirectly = true
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.treeText = treeText

	landed, broke, err := landPrerequisites(ctx, cargoRoot, t.name, targetFrom(t, floor, present), floor)
	if err != nil {
		return p, err
	}
	p.broke = broke
	if !landed {
		return p, nil
	}

	if p.present, err = presentVersions(ctx, cargoRoot, t.name); err != nil {
		return p, err
	}
	if !t.isPrecise && floorSatisfiedInLine(t, p.present, floor) {
		log.Infof("%s already satisfies >= %s after raising its prerequisites", t.name, floor)
		p.done = true
		return p, nil
	}
	p.treeText, err = targetTree(ctx, cargoRoot, t, p.present)
	if errors.Is(err, ErrCrateNotActivated) {
		pinLockedDependency(ctx, cargoRoot, t, floor, p.present)
		p.pinnedDirectly = true
		return p, nil
	}
	return p, err
}

// targetTree returns the target's inverted dependency tree, scoped so cargo emits
// a single tree even when the crate is locked at several versions (see
// invertedTreeSpec).
func targetTree(ctx context.Context, cargoRoot string, t target, present []string) (string, error) {
	treeSpec, err := invertedTreeSpec(t.name, t, present)
	if err != nil {
		return "", err
	}
	return cargoTreeInverted(ctx, cargoRoot, treeSpec)
}

// targetFrom returns the locked version of the target being replaced: the
// instance in the requested line (the "from" version for =precise), or the
// highest locked version for a move onto a new line.
func targetFrom(t target, floor string, present []string) string {
	line := floor
	if t.isPrecise {
		line = t.version
	}
	if from := inLineVersion(line, present); from != "" {
		return from
	}
	return maxVersion(present)
}

// landInactivePrerequisites raises the prerequisites of a crate the tree cannot
// see, best-effort: on failure it restores the files the attempt touched and logs
// a warning instead of aborting. It returns the target's locked versions.
func landInactivePrerequisites(ctx context.Context, cargoRoot string, t target, floor string, present []string) []string {
	log := clog.FromContext(ctx)
	snap := snapshotProject(ctx, cargoRoot)
	landed, _, err := landPrerequisites(ctx, cargoRoot, t.name, targetFrom(t, floor, present), floor)
	if err != nil {
		log.Warnf("could not raise the prerequisites of inactive dependency %s %s (%v); continuing without them", t.name, floor, err)
		if rerr := snap.restore(ctx); rerr != nil {
			log.Warnf("restoring the project after the failed prerequisite raise: %v", rerr)
		}
		return present
	}
	if !landed {
		return present
	}
	if after, perr := presentVersions(ctx, cargoRoot, t.name); perr == nil {
		return after
	}
	return present
}

// landBoundaryPrerequisites raises anything a boundary crate's new version requires
// but the lock holds below it, before the boundary is pinned. The target's own
// prerequisites were landed by prepareTarget, so a boundary that is the target is
// skipped. It returns the lock, re-read if anything was landed.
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
