package skillsrc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type Options struct {
	ProjectRoot  string
	ManifestPath string
	LockPath     string
	TargetDir    string
	CacheDir     string
	LockDir      string
	GitBinary    string
}

type Result struct {
	Fetches      []FetchEvent  `json:"fetches,omitempty"`
	Warnings     []string      `json:"warnings,omitempty"`
	Skills       []SkillAction `json:"skills,omitempty"`
	Changes      []Change      `json:"changes,omitempty"`
	LocalSkipped []string      `json:"local_skipped,omitempty"`
}

type FetchEvent struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
	Commit string `json:"commit,omitempty"`
}

type SkillAction struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

type Change struct {
	Source string `json:"source"`
	Old    string `json:"old,omitempty"`
	New    string `json:"new"`
}

type OutdatedSource struct {
	Source string
	Skills []string
	Old    GitRevision
	New    GitRevision
}

type LocalOutdatedSource struct {
	Source        string
	ChangedSkills []string
}

type OutdatedResult struct {
	Sources      []OutdatedSource
	LocalSources []LocalOutdatedSource
	Fetches      []FetchEvent
}

type Engine struct{ options Options }

func NewEngine(options Options) *Engine { return &Engine{options: options} }

func (engine *Engine) newInstaller() *installer {
	lockDir := engine.options.LockDir
	if lockDir == "" {
		lockDir = filepath.Join(filepath.Dir(engine.options.CacheDir), "locks")
	}
	return newInstaller(engine.options.TargetDir, engine.options.ManifestPath, lockDir)
}

func (engine *Engine) Add(ctx context.Context, source ManifestSource, requested []string, all, userOnly bool) ([]string, Result, error) {
	var available []string
	var result Result
	installer := engine.newInstaller()
	err := installer.withLock(ctx, func() error {
		var operationErr error
		available, result, operationErr = engine.addLocked(ctx, installer, source, requested, all, userOnly)
		return operationErr
	})
	return available, result, err
}

func (engine *Engine) addLocked(ctx context.Context, installer *installer, source ManifestSource, requested []string, all, userOnly bool) ([]string, Result, error) {
	manifest, err := LoadManifest(engine.options.ManifestPath)
	if err != nil {
		return nil, Result{}, err
	}
	oldLock, err := LoadLock(engine.options.LockPath)
	if err != nil {
		return nil, Result{}, err
	}
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	available, warnings, lockedCommit, lockedSource, err := engine.discoverForAdd(ctx, source, manifest, oldLock, git)
	result := Result{Fetches: git.Fetches(), Warnings: warnings}
	if err != nil {
		return nil, result, err
	}
	selected, err := selectAddedSkills(available, requested, all)
	if err != nil {
		if lockedCommit != "" {
			return available, result, fmt.Errorf("requested skill is not available at locked revision %.12s; run 'skillsrc update %s' before adding it: %w", lockedCommit, lockedSource, err)
		}
		return available, result, err
	}
	if len(selected) == 0 {
		return available, result, nil
	}
	declared := manifestSkillNames(manifest)
	if err := addSkillsToManifest(&manifest, source, selected, userOnly); err != nil {
		return available, result, err
	}
	if err := validateManifest(&manifest); err != nil {
		return available, result, err
	}
	added := newlySelectedSkills(selected, declared)
	if len(added) == 0 {
		return available, result, nil
	}
	sourceIndex, err := manifestSourceIndex(manifest, source)
	if err != nil {
		return available, result, err
	}
	resolved, previous, err := engine.resolveAddedSource(ctx, manifest.Sources[sourceIndex], added, oldLock, git)
	result.Fetches = git.Fetches()
	if err != nil {
		return available, result, err
	}
	defer cleanupResolvedSources([]resolvedSource{resolved})
	newLock := mergeAddedLock(oldLock, resolved.lock, previous)
	if err := ValidateLock(newLock); err != nil {
		return available, result, err
	}
	if err := writeManifest(engine.options.ManifestPath, manifest); err != nil {
		return available, result, err
	}
	actions, err := engine.applyAddedLocked(ctx, installer, manifest, oldLock, newLock, resolved)
	result.Skills = actions
	if err != nil {
		return available, result, fmt.Errorf("manifest updated; sync incomplete: %w", err)
	}
	return available, result, nil
}

func manifestSkillNames(manifest Manifest) map[string]struct{} {
	names := make(map[string]struct{})
	for _, source := range manifest.Sources {
		for _, name := range source.Skills {
			names[name] = struct{}{}
		}
	}
	return names
}

func newlySelectedSkills(selected []string, declared map[string]struct{}) []string {
	seen := make(map[string]struct{}, len(selected))
	var added []string
	for _, name := range selected {
		if _, exists := declared[name]; exists {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		added = append(added, name)
	}
	return added
}

func selectAddedSkills(available, requested []string, all bool) ([]string, error) {
	selected := append([]string(nil), requested...)
	if all || len(requested) == 0 && len(available) == 1 {
		selected = append([]string(nil), available...)
	}
	found := make(map[string]struct{}, len(available))
	for _, name := range available {
		found[name] = struct{}{}
	}
	for _, name := range selected {
		if _, ok := found[name]; !ok {
			return nil, &ValidationError{Problem: fmt.Sprintf("selected skill %q was not found", name)}
		}
	}
	return selected, nil
}

func addSkillsToManifest(manifest *Manifest, source ManifestSource, selected []string, userOnly bool) error {
	index, err := manifestSourceIndex(*manifest, source)
	if err != nil {
		return err
	}
	already := make(map[string]int)
	for sourceIndex, declared := range manifest.Sources {
		for _, name := range declared.Skills {
			already[name] = sourceIndex
		}
	}
	if index < 0 {
		index = len(manifest.Sources)
		source.Skills = nil
		source.ResolvedPath = ""
		manifest.Sources = append(manifest.Sources, source)
	}
	selectedSet := make(map[string]struct{}, len(manifest.Sources[index].Skills))
	for _, name := range manifest.Sources[index].Skills {
		selectedSet[name] = struct{}{}
	}
	if userOnly && manifest.Sources[index].DisableModelInvocation == nil {
		manifest.Sources[index].DisableModelInvocation = make(map[string]bool)
	}
	for _, name := range selected {
		if owner, exists := already[name]; exists && owner != index {
			return &ValidationError{Problem: fmt.Sprintf("skill %q is already declared by another source", name)}
		}
		if _, exists := selectedSet[name]; !exists {
			manifest.Sources[index].Skills = append(manifest.Sources[index].Skills, name)
			selectedSet[name] = struct{}{}
			if userOnly {
				manifest.Sources[index].DisableModelInvocation[name] = true
			}
		}
	}
	return nil
}

func (engine *Engine) Remove(ctx context.Context, names []string) (Result, error) {
	var result Result
	installer := engine.newInstaller()
	err := installer.withLock(ctx, func() error {
		var operationErr error
		result, operationErr = engine.removeLocked(ctx, installer, names)
		return operationErr
	})
	return result, err
}

func (engine *Engine) removeLocked(ctx context.Context, installer *installer, names []string) (Result, error) {
	manifest, oldLock, err := engine.load()
	if err != nil {
		return Result{}, err
	}
	if err := removeSkillsFromManifest(&manifest, names); err != nil {
		return Result{}, err
	}
	return engine.applyManifestChange(ctx, installer, manifest, oldLock)
}

func (engine *Engine) applyManifestChange(ctx context.Context, installer *installer, manifest Manifest, oldLock Lock) (Result, error) {
	filteredLock := lockForManifest(oldLock, manifest)
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	resolved, err := engine.resolve(ctx, manifest, filteredLock, git, nil, false)
	result := Result{Fetches: git.Fetches()}
	if err != nil {
		return result, err
	}
	newLock := lockFromResolved(resolved)
	if err := ValidateLock(newLock); err != nil {
		cleanupResolvedSources(resolved)
		return result, err
	}
	if err := writeManifest(engine.options.ManifestPath, manifest); err != nil {
		cleanupResolvedSources(resolved)
		return result, err
	}
	actions, err := engine.applyLocked(ctx, installer, manifest, oldLock, newLock, resolved)
	result.Skills = actions
	if err != nil {
		return result, fmt.Errorf("manifest updated; sync incomplete: %w", err)
	}
	return result, nil
}

func removeSkillsFromManifest(manifest *Manifest, names []string) error {
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}
	declared := make(map[string]struct{})
	for _, source := range manifest.Sources {
		for _, name := range source.Skills {
			declared[name] = struct{}{}
		}
	}
	for _, name := range names {
		if _, ok := declared[name]; !ok {
			return &ValidationError{Problem: fmt.Sprintf("skill %q is not declared", name)}
		}
	}
	keptSources := manifest.Sources[:0]
	for _, source := range manifest.Sources {
		keptSkills := source.Skills[:0]
		for _, name := range source.Skills {
			if _, remove := wanted[name]; !remove {
				keptSkills = append(keptSkills, name)
			}
		}
		if len(keptSkills) > 0 {
			source.Skills = keptSkills
			keptSources = append(keptSources, source)
		}
	}
	manifest.Sources = keptSources
	return nil
}

func lockForManifest(lock Lock, manifest Manifest) Lock {
	filtered := Lock{Version: SchemaVersion}
	for _, source := range manifest.Sources {
		selected := make(map[string]struct{}, len(source.Skills))
		for _, name := range source.Skills {
			selected[name] = struct{}{}
		}
		for _, locked := range lock.Sources {
			matches := locked.Ref == source.Ref
			if source.Repo != "" {
				repository, err := NormalizeRepository(source.Repo)
				matches = matches && err == nil && locked.Kind == SourceGit && locked.Identity == repository.Identity
			} else {
				matches = matches && locked.Kind == SourceLocal && locked.Path == source.Path
			}
			if !matches {
				continue
			}
			kept := locked
			kept.Skills = nil
			for _, skill := range locked.Skills {
				if _, ok := selected[skill.Name]; ok {
					kept.Skills = append(kept.Skills, skill)
				}
			}
			if len(kept.Skills) != len(selected) {
				break
			}
			filtered.Sources = append(filtered.Sources, kept)
			break
		}
	}
	return filtered
}

func writeManifest(path string, manifest Manifest) error {
	encoded, err := EncodeManifest(manifest)
	if err != nil {
		return err
	}
	writePath := path
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect manifest path: %w", err)
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		writePath, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve manifest symlink: %w", err)
		}
	}
	if err := writeAtomic(writePath, encoded, 0o644); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

func manifestSourceIndex(manifest Manifest, candidate ManifestSource) (int, error) {
	if candidate.Repo != "" {
		wanted, err := NormalizeRepository(candidate.Repo)
		if err != nil {
			return -1, err
		}
		for index, source := range manifest.Sources {
			if source.Repo == "" || source.Ref != candidate.Ref {
				continue
			}
			repository, err := NormalizeRepository(source.Repo)
			if err != nil {
				return -1, err
			}
			if repository.Identity == wanted.Identity {
				return index, nil
			}
		}
		return -1, nil
	}
	for index, source := range manifest.Sources {
		if source.Path != "" && filepath.Clean(source.ResolvedPath) == filepath.Clean(candidate.ResolvedPath) {
			return index, nil
		}
	}
	return -1, nil
}

func (engine *Engine) discoverForAdd(ctx context.Context, source ManifestSource, manifest Manifest, lock Lock, git *GitOperation) ([]string, []string, string, string, error) {
	index, err := manifestSourceIndex(manifest, source)
	if err != nil || index < 0 || source.Repo == "" {
		available, warnings, discoverErr := engine.discover(ctx, source, git)
		return available, warnings, "", "", discoverErr
	}
	existing := manifest.Sources[index]
	repository, err := NormalizeRepository(existing.Repo)
	if err != nil {
		return nil, nil, "", "", err
	}
	previous := matchingLockSource(lock, existing, repository.Identity)
	if previous == nil {
		available, warnings, discoverErr := engine.discover(ctx, source, git)
		return available, warnings, "", "", discoverErr
	}
	commit, err := git.Resolve(ctx, existing.Repo, existing.Ref, false, previous.Commit)
	if err != nil {
		return nil, nil, previous.Commit, existing.Repo, err
	}
	root, err := os.MkdirTemp("", "skillsrc-git-")
	if err != nil {
		return nil, nil, commit, existing.Repo, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	if err := git.Materialize(ctx, existing.Repo, commit, root); err != nil {
		return nil, nil, commit, existing.Repo, err
	}
	available, warnings, err := discoveredNames(root)
	if err != nil {
		return nil, nil, commit, existing.Repo, err
	}
	return available, warnings, commit, existing.Repo, nil
}

func (engine *Engine) Discover(ctx context.Context, source ManifestSource) ([]string, Result, error) {
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	names, warnings, err := engine.discover(ctx, source, git)
	return names, Result{Fetches: git.Fetches(), Warnings: warnings}, err
}

func (engine *Engine) discover(ctx context.Context, source ManifestSource, git *GitOperation) ([]string, []string, error) {
	root := source.ResolvedPath
	if source.Repo != "" {
		commit, err := git.Resolve(ctx, source.Repo, source.Ref, true, "")
		if err != nil {
			return nil, nil, err
		}
		root, err = os.MkdirTemp("", "skillsrc-discover-")
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = os.RemoveAll(root) }()
		if err := git.Materialize(ctx, source.Repo, commit, root); err != nil {
			return nil, nil, err
		}
	}
	return discoveredNames(root)
}

func discoveredNames(root string) ([]string, []string, error) {
	discovered, warnings, err := DiscoverSkillsWithWarnings(root)
	if err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(discovered))
	for name := range discovered {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, warnings, nil
}

type resolvedSource struct {
	lock LockSource
	root string
}

func (engine *Engine) Sync(ctx context.Context) (Result, error) {
	var result Result
	installer := engine.newInstaller()
	err := installer.withLock(ctx, func() error {
		var operationErr error
		result, operationErr = engine.syncLocked(ctx, installer)
		return operationErr
	})
	return result, err
}

func (engine *Engine) syncLocked(ctx context.Context, installer *installer) (Result, error) {
	manifest, oldLock, err := engine.load()
	if err != nil {
		return Result{}, err
	}
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	resolved, err := engine.resolve(ctx, manifest, oldLock, git, nil, false)
	if err != nil {
		return Result{Fetches: git.Fetches()}, err
	}
	newLock := lockFromResolved(resolved)
	if err := ValidateLock(newLock); err != nil {
		cleanupResolvedSources(resolved)
		return Result{Fetches: git.Fetches()}, err
	}
	actions, err := engine.applyLocked(ctx, installer, manifest, oldLock, newLock, resolved)
	if err != nil {
		return Result{Fetches: git.Fetches(), Skills: actions}, err
	}
	return Result{Fetches: git.Fetches(), Skills: actions}, nil
}

// Outdated resolves selected sources and reports Git revisions or local content
// changes without modifying the manifest, lockfile, or installed skills.
func (engine *Engine) Outdated(ctx context.Context, selectors []string) (OutdatedResult, error) {
	manifest, oldLock, err := engine.load()
	if err != nil {
		return OutdatedResult{}, err
	}
	selected, err := selectUpdates(manifest, selectors)
	if err != nil {
		return OutdatedResult{}, err
	}
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	var sources []OutdatedSource
	var localSources []LocalOutdatedSource
	for index, source := range manifest.Sources {
		if !selected[index] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return OutdatedResult{Fetches: git.Fetches()}, err
		}
		if source.Path != "" {
			current, err := resolveLocalSource(source)
			if err != nil {
				return OutdatedResult{Fetches: git.Fetches()}, fmt.Errorf("local source %q: %w", source.Path, err)
			}
			localSources = append(localSources, LocalOutdatedSource{
				Source:        source.Path,
				ChangedSkills: changedLocalSkills(oldLock, source, current.lock),
			})
			continue
		}
		outdated, err := engine.outdatedGitSource(ctx, git, oldLock, source)
		if err != nil {
			return OutdatedResult{Fetches: git.Fetches()}, err
		}
		sources = append(sources, outdated)
	}
	return OutdatedResult{
		Sources:      sources,
		LocalSources: localSources,
		Fetches:      git.Fetches(),
	}, nil
}

func (engine *Engine) outdatedGitSource(ctx context.Context, git *GitOperation, oldLock Lock, source ManifestSource) (OutdatedSource, error) {
	repository, err := NormalizeRepository(source.Repo)
	if err != nil {
		return OutdatedSource{}, err
	}
	previous := matchingLockSource(oldLock, source, repository.Identity)
	lockedCommit := ""
	if previous != nil {
		lockedCommit = previous.Commit
	}
	currentCommit, err := git.Resolve(ctx, source.Repo, source.Ref, true, lockedCommit)
	if err != nil {
		return OutdatedSource{}, err
	}
	var oldRevision GitRevision
	if lockedCommit != "" {
		oldRevision, err = git.Revision(ctx, source.Repo, lockedCommit)
		if err != nil {
			return OutdatedSource{}, err
		}
	}
	newRevision, err := git.Revision(ctx, source.Repo, currentCommit)
	if err != nil {
		return OutdatedSource{}, err
	}
	var changedSkills []string
	if lockedCommit != currentCommit {
		changedSkills, err = engine.changedGitSkills(ctx, git, source, repository.Identity, currentCommit, previous)
		if err != nil {
			return OutdatedSource{}, err
		}
	}
	return OutdatedSource{Source: source.Repo, Skills: changedSkills, Old: oldRevision, New: newRevision}, nil
}

func (engine *Engine) changedGitSkills(ctx context.Context, git *GitOperation, source ManifestSource, identity, commit string, previous *LockSource) ([]string, error) {
	root, err := os.MkdirTemp("", "skillsrc-git-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	if err := git.Materialize(ctx, source.Repo, commit, root); err != nil {
		return nil, err
	}
	current, err := resolveDiscoveredSource(root, LockSource{Kind: SourceGit, Identity: identity, Repo: source.Repo, Ref: source.Ref, Commit: commit}, source)
	if err != nil {
		return nil, fmt.Errorf("git source %q at %s: %w", source.Repo, commit, err)
	}
	return changedSkillHashes(previous, current.lock), nil
}

func changedSkillHashes(previous *LockSource, current LockSource) []string {
	if previous == nil {
		changed := make([]string, 0, len(current.Skills))
		for _, skill := range current.Skills {
			changed = append(changed, skill.Name)
		}
		sort.Strings(changed)
		return changed
	}
	lockedHashes := make(map[string]string, len(previous.Skills))
	for _, skill := range previous.Skills {
		lockedHashes[skill.Name] = skill.Hash
	}
	currentHashes := make(map[string]string, len(current.Skills))
	var changed []string
	for _, skill := range current.Skills {
		currentHashes[skill.Name] = skill.Hash
		if lockedHashes[skill.Name] != skill.Hash {
			changed = append(changed, skill.Name)
		}
	}
	for name := range lockedHashes {
		if _, exists := currentHashes[name]; !exists {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

func changedLocalSkills(lock Lock, manifestSource ManifestSource, current LockSource) []string {
	var candidates []*LockSource
	for index := range lock.Sources {
		locked := &lock.Sources[index]
		if locked.Kind == SourceLocal &&
			locked.Identity == current.Identity &&
			locked.Path == manifestSource.Path &&
			selectsExactly(locked.Skills, manifestSource.Skills) {
			candidates = append(candidates, locked)
		}
	}
	if len(candidates) != 1 {
		changed := append([]string(nil), manifestSource.Skills...)
		sort.Strings(changed)
		return changed
	}

	currentByName := make(map[string]LockedSkill, len(current.Skills))
	for _, skill := range current.Skills {
		currentByName[skill.Name] = skill
	}
	lockedByName := make(map[string]LockedSkill, len(candidates[0].Skills))
	for _, skill := range candidates[0].Skills {
		lockedByName[skill.Name] = skill
	}
	names := append([]string(nil), manifestSource.Skills...)
	var changed []string
	for _, name := range names {
		lockedSkill, wasLocked := lockedByName[name]
		currentSkill, exists := currentByName[name]
		if !wasLocked || !exists || lockedSkill.Path != currentSkill.Path ||
			lockedSkill.Hash != currentSkill.Hash ||
			lockedSkill.SourceDisablesModelInvocation != currentSkill.SourceDisablesModelInvocation {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

func selectsExactly(locked []LockedSkill, declared []string) bool {
	if len(locked) != len(declared) {
		return false
	}
	remaining := make(map[string]struct{}, len(declared))
	for _, name := range declared {
		remaining[name] = struct{}{}
	}
	for _, skill := range locked {
		if _, ok := remaining[skill.Name]; !ok {
			return false
		}
		delete(remaining, skill.Name)
	}
	return len(remaining) == 0
}

func (engine *Engine) Update(ctx context.Context, selectors []string) (Result, error) {
	var result Result
	installer := engine.newInstaller()
	err := installer.withLock(ctx, func() error {
		var operationErr error
		result, operationErr = engine.updateLocked(ctx, installer, selectors)
		return operationErr
	})
	return result, err
}

func (engine *Engine) updateLocked(ctx context.Context, installer *installer, selectors []string) (Result, error) {
	manifest, oldLock, err := engine.load()
	if err != nil {
		return Result{}, err
	}
	selected, err := selectUpdates(manifest, selectors)
	if err != nil {
		return Result{}, err
	}
	git := NewGitOperation(engine.options.CacheDir, engine.options.GitBinary)
	resolved, err := engine.resolve(ctx, manifest, oldLock, git, selected, true)
	if err != nil {
		return Result{Fetches: git.Fetches()}, err
	}
	newLock := lockFromResolved(resolved)
	if err := ValidateLock(newLock); err != nil {
		cleanupResolvedSources(resolved)
		return Result{Fetches: git.Fetches()}, err
	}
	changes := lockChanges(oldLock, newLock, selected)
	locals := selectedLocalSources(manifest, selected)
	actions, err := engine.applyLocked(ctx, installer, manifest, oldLock, newLock, resolved)
	if err != nil {
		return Result{Fetches: git.Fetches(), Skills: actions, Changes: changes, LocalSkipped: locals}, err
	}
	return Result{Fetches: git.Fetches(), Skills: actions, Changes: changes, LocalSkipped: locals}, nil
}

func (engine *Engine) load() (Manifest, Lock, error) {
	manifest, err := LoadManifest(engine.options.ManifestPath)
	if err != nil {
		return Manifest{}, Lock{}, err
	}
	lock, err := LoadLock(engine.options.LockPath)
	if err != nil {
		return Manifest{}, Lock{}, err
	}
	return manifest, lock, nil
}

func (engine *Engine) resolve(ctx context.Context, manifest Manifest, oldLock Lock, git *GitOperation, selected map[int]bool, updating bool) ([]resolvedSource, error) {
	resolved := make([]resolvedSource, 0, len(manifest.Sources))
	for index, source := range manifest.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if source.Path != "" {
			entry, err := resolveLocalSource(source)
			if err != nil {
				return nil, fmt.Errorf("local source %q: %w", source.Path, err)
			}
			resolved = append(resolved, entry)
			continue
		}

		repository, err := NormalizeRepository(source.Repo)
		if err != nil {
			return nil, err
		}
		previous := matchingLockSource(oldLock, source, repository.Identity)
		refresh := previous == nil
		lockedCommit := ""
		if previous != nil {
			lockedCommit = previous.Commit
		}
		if updating && selected[index] && !isCommitID(source.Ref) {
			refresh = true
		}
		commit, err := git.Resolve(ctx, source.Repo, source.Ref, refresh, lockedCommit)
		if err != nil {
			return nil, err
		}
		root, err := os.MkdirTemp("", "skillsrc-git-")
		if err != nil {
			return nil, err
		}
		if err := git.Materialize(ctx, source.Repo, commit, root); err != nil {
			_ = os.RemoveAll(root)
			return nil, err
		}
		entry, err := resolveDiscoveredSource(root, LockSource{Kind: SourceGit, Identity: repository.Identity, Repo: source.Repo, Ref: source.Ref, Commit: commit}, source)
		if err != nil {
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("git source %q at %s: %w", source.Repo, commit, err)
		}
		entry.root = root
		resolved = append(resolved, entry)
	}
	return resolved, nil
}

func resolveLocalSource(source ManifestSource) (resolvedSource, error) {
	identityPath := localIdentityPath(source.Path)
	entry := LockSource{Kind: SourceLocal, Identity: LocalIdentity(identityPath), Path: source.Path}
	return resolveDiscoveredSource(source.ResolvedPath, entry, source)
}

func resolveDiscoveredSource(root string, lockSource LockSource, source ManifestSource) (resolvedSource, error) {
	found, err := DiscoverSkills(root)
	if err != nil {
		return resolvedSource{}, err
	}
	selected := append([]string(nil), source.Skills...)
	for _, name := range selected {
		discovered, ok := found[name]
		if !ok {
			return resolvedSource{}, &ValidationError{Problem: fmt.Sprintf("selected skill %q was not found", name)}
		}
		sourceDir := root
		if discovered.Path != "." {
			if err := ValidateRelativeSkillPath(discovered.Path); err != nil {
				return resolvedSource{}, err
			}
			sourceDir = filepath.Join(root, filepath.FromSlash(discovered.Path))
		}
		hash, err := HashSkill(sourceDir)
		if err != nil {
			return resolvedSource{}, err
		}
		sourceDisablesModels, err := sourceDisablesModelInvocation(sourceDir)
		if err != nil {
			return resolvedSource{}, err
		}
		lockSource.Skills = append(lockSource.Skills, LockedSkill{
			Name:                          name,
			Path:                          discovered.Path,
			Hash:                          hash,
			SourceDisablesModelInvocation: sourceDisablesModels,
		})
	}
	return resolvedSource{lock: lockSource, root: root}, nil
}

func (engine *Engine) resolveAddedSource(ctx context.Context, source ManifestSource, added []string, oldLock Lock, git *GitOperation) (resolvedSource, int, error) {
	if source.Path != "" {
		lockSource := LockSource{Kind: SourceLocal, Identity: LocalIdentity(localIdentityPath(source.Path)), Path: source.Path}
		previous := matchingLockSourceForAddition(oldLock, source, lockSource.Kind, lockSource.Identity)
		resolved, err := resolveDiscoveredSource(source.ResolvedPath, lockSource, ManifestSource{Skills: added})
		return resolved, previous, err
	}

	repository, err := NormalizeRepository(source.Repo)
	if err != nil {
		return resolvedSource{}, -1, err
	}
	previous := matchingLockSourceForAddition(oldLock, source, SourceGit, repository.Identity)
	lockedCommit := ""
	if previous >= 0 {
		lockedCommit = oldLock.Sources[previous].Commit
	}
	commit, err := git.Resolve(ctx, source.Repo, source.Ref, previous < 0, lockedCommit)
	if err != nil {
		return resolvedSource{}, previous, err
	}
	root, err := os.MkdirTemp("", "skillsrc-git-")
	if err != nil {
		return resolvedSource{}, previous, err
	}
	if err := git.Materialize(ctx, source.Repo, commit, root); err != nil {
		_ = os.RemoveAll(root)
		return resolvedSource{}, previous, err
	}
	resolved, err := resolveDiscoveredSource(root, LockSource{Kind: SourceGit, Identity: repository.Identity, Repo: source.Repo, Ref: source.Ref, Commit: commit}, ManifestSource{Skills: added})
	if err != nil {
		_ = os.RemoveAll(root)
		var validation *ValidationError
		if previous >= 0 && errors.As(err, &validation) && strings.Contains(validation.Problem, "was not found") {
			return resolvedSource{}, previous, fmt.Errorf("requested skill is not available at locked revision %.12s; run 'skillsrc update %s' before adding it: %w", commit, source.Repo, err)
		}
		return resolvedSource{}, previous, err
	}
	resolved.root = root
	return resolved, previous, nil
}

func matchingLockSourceForAddition(lock Lock, source ManifestSource, kind SourceKind, identity string) int {
	selected := make(map[string]struct{}, len(source.Skills))
	for _, name := range source.Skills {
		selected[name] = struct{}{}
	}
	best, bestSkills := -1, -1
	for index, candidate := range lock.Sources {
		if candidate.Kind != kind || candidate.Identity != identity {
			continue
		}
		if kind == SourceGit && (candidate.Repo != source.Repo || candidate.Ref != source.Ref) {
			continue
		}
		if kind == SourceLocal && candidate.Path != source.Path {
			continue
		}
		contained := true
		for _, skill := range candidate.Skills {
			if _, ok := selected[skill.Name]; !ok {
				contained = false
				break
			}
		}
		if contained && len(candidate.Skills) > bestSkills {
			best, bestSkills = index, len(candidate.Skills)
		}
	}
	return best
}

func mergeAddedLock(oldLock Lock, added LockSource, previous int) Lock {
	merged := Lock{Version: SchemaVersion, Sources: append([]LockSource(nil), oldLock.Sources...)}
	if previous < 0 {
		merged.Sources = append(merged.Sources, added)
		return merged
	}
	current := merged.Sources[previous]
	current.Skills = append(append([]LockedSkill(nil), current.Skills...), added.Skills...)
	merged.Sources[previous] = current
	return merged
}

func (engine *Engine) applyAddedLocked(ctx context.Context, installer *installer, manifest Manifest, oldLock, newLock Lock, resolved resolvedSource) ([]SkillAction, error) {
	if err := engine.preflightInstallations(installer, []resolvedSource{resolved}, oldLock, newLock); err != nil {
		return nil, err
	}
	if err := engine.prepareProjectMutation(oldLock, newLock); err != nil {
		return nil, err
	}
	disabled := make(map[string]bool)
	for _, source := range manifest.Sources {
		for _, name := range source.Skills {
			disabled[name] = source.DisableModelInvocation[name]
		}
	}
	var actions []SkillAction
	for _, skill := range resolved.lock.Skills {
		action, err := engine.installResolvedSkill(ctx, installer, resolved.root, skill, oldLock, disabled[skill.Name])
		if err != nil {
			return actions, engine.handleInstallFailure(err, oldLock, newLock, skill.Name)
		}
		actions = append(actions, action)
	}
	if err := engine.persistAppliedLock(newLock); err != nil {
		return actions, err
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].Name < actions[j].Name })
	return actions, nil
}

func (engine *Engine) applyLocked(ctx context.Context, installer *installer, manifest Manifest, oldLock, newLock Lock, resolved []resolvedSource) ([]SkillAction, error) {
	defer cleanupResolvedSources(resolved)

	if err := engine.preflightInstallations(installer, resolved, oldLock, newLock); err != nil {
		return nil, err
	}
	if err := engine.prepareProjectMutation(oldLock, newLock); err != nil {
		return nil, err
	}
	disabled := make(map[string]bool)
	for _, source := range manifest.Sources {
		for _, name := range source.Skills {
			disabled[name] = source.DisableModelInvocation[name]
		}
	}
	var actions []SkillAction
	for _, source := range resolved {
		for _, skill := range source.lock.Skills {
			action, err := engine.installResolvedSkill(ctx, installer, source.root, skill, oldLock, disabled[skill.Name])
			if err != nil {
				return actions, engine.handleInstallFailure(err, oldLock, newLock, skill.Name)
			}
			actions = append(actions, action)
		}
	}
	pruned, err := engine.pruneRemovedSkills(installer, oldLock, newLock)
	actions = append(actions, pruned...)
	if err != nil {
		return actions, err
	}
	if err := engine.persistAppliedLock(newLock); err != nil {
		return actions, err
	}
	sort.Slice(actions, func(i, j int) bool {
		if actions[i].Action != actions[j].Action {
			return actions[i].Action < actions[j].Action
		}
		return actions[i].Name < actions[j].Name
	})
	return actions, nil
}

func (engine *Engine) preflightInstallations(installer *installer, resolved []resolvedSource, oldLock, newLock Lock) error {
	var failures []error
	excluded := make(map[string]struct{})
	for _, source := range resolved {
		for _, skill := range source.lock.Skills {
			if err := installer.validateInstallTarget(skill.Name); err != nil {
				failures = append(failures, fmt.Errorf("install %q: %w", skill.Name, err))
				if errors.Is(err, errUnmanagedCollision) {
					excluded[skill.Name] = struct{}{}
				}
			}
		}
	}
	if len(excluded) > 0 && engine.options.ProjectRoot != "" {
		if err := WriteManagedGitignore(engine.options.ProjectRoot, pendingProjectLock(oldLock, newLock, excluded)); err != nil {
			failures = append(failures, fmt.Errorf("restore project metadata after collision: %w", err))
		}
	}
	return errors.Join(failures...)
}

func cleanupResolvedSources(resolved []resolvedSource) {
	for _, source := range resolved {
		if source.lock.Kind == SourceGit {
			_ = os.RemoveAll(source.root)
		}
	}
}

func (engine *Engine) installResolvedSkill(ctx context.Context, installer *installer, root string, skill LockedSkill, oldLock Lock, disabled bool) (SkillAction, error) {
	dir := root
	if skill.Path != "." {
		dir = filepath.Join(root, filepath.FromSlash(skill.Path))
	}
	state := installedStatus(installer, engine.options.TargetDir, skill, disabled)
	oldState := ""
	invocationAction := ""
	if oldSkill, ok := lockSkill(oldLock, skill.Name); ok {
		oldState = installedStatus(installer, engine.options.TargetDir, oldSkill, disabled)
		marker, managed := installedMarker(installer, filepath.Join(engine.options.TargetDir, skill.Name), skill.Name)
		if managed && marker.DisableModelInvocation != disabled &&
			installedStatus(installer, engine.options.TargetDir, oldSkill, marker.DisableModelInvocation) == "current" {
			wasDisabled := marker.DisableModelInvocation || oldSkill.SourceDisablesModelInvocation
			nowDisabled := disabled || skill.SourceDisablesModelInvocation
			invocationAction = "updated"
			if wasDisabled != nowDisabled {
				invocationAction = "enabled"
				if nowDisabled {
					invocationAction = "disabled"
				}
			}
		}
	}
	if err := installer.install(ctx, skill.Name, dir, skill.Hash, disabled); err != nil {
		return SkillAction{}, fmt.Errorf("install %q: %w", skill.Name, err)
	}
	action := "repaired"
	if state == "missing" {
		action = "installed"
	} else if state == "current" {
		action = "unchanged"
	} else if invocationAction != "" {
		action = invocationAction
	} else if oldState == "current" {
		action = "updated"
	}
	return SkillAction{Name: skill.Name, Action: action}, nil
}

// pruneRemovedSkills removes what the old lock had and the new one drops, and
// any other install this manifest owns that the new lock does not name: a lock
// changed by version control or by hand never passes through the old one.
func (engine *Engine) pruneRemovedSkills(installer *installer, oldLock, newLock Lock) ([]SkillAction, error) {
	desired := lockSkillNames(newLock)
	candidates := lockSkillNames(oldLock)
	owned, err := ownedInstalls(installer, engine.options.TargetDir)
	if err != nil {
		return nil, err
	}
	for _, name := range owned {
		candidates[name] = struct{}{}
	}
	var oldNames []string
	for name := range candidates {
		oldNames = append(oldNames, name)
	}
	sort.Strings(oldNames)

	var actions []SkillAction
	for _, name := range oldNames {
		if _, keep := desired[name]; keep {
			continue
		}
		_, statErr := os.Lstat(filepath.Join(engine.options.TargetDir, name))
		if err := installer.prune(name); err != nil {
			return actions, err
		}
		if statErr == nil {
			actions = append(actions, SkillAction{Name: name, Action: "pruned"})
		}
	}
	return actions, nil
}

func (engine *Engine) prepareProjectMutation(oldLock, newLock Lock) error {
	if engine.options.ProjectRoot == "" {
		return nil
	}
	if err := EnsureRootGitignore(engine.options.ProjectRoot); err != nil {
		return fmt.Errorf("prepare project metadata before installation: %w", err)
	}
	if err := WriteManagedGitignore(engine.options.ProjectRoot, pendingProjectLock(oldLock, newLock, nil)); err != nil {
		return fmt.Errorf("prepare project metadata before installation: %w", err)
	}
	return nil
}

func (engine *Engine) handleInstallFailure(installErr error, oldLock, newLock Lock, skillName string) error {
	if engine.options.ProjectRoot == "" || !errors.Is(installErr, errUnmanagedCollision) {
		return installErr
	}
	if err := WriteManagedGitignore(engine.options.ProjectRoot, pendingProjectLock(oldLock, newLock, map[string]struct{}{skillName: {}})); err != nil {
		return errors.Join(installErr, fmt.Errorf("restore project metadata after collision: %w", err))
	}
	return installErr
}

func pendingProjectLock(oldLock, newLock Lock, excluded map[string]struct{}) Lock {
	pending := Lock{Version: SchemaVersion}
	for _, source := range append(append([]LockSource(nil), oldLock.Sources...), newLock.Sources...) {
		filtered := source
		filtered.Skills = nil
		for _, skill := range source.Skills {
			if _, skip := excluded[skill.Name]; !skip {
				filtered.Skills = append(filtered.Skills, skill)
			}
		}
		pending.Sources = append(pending.Sources, filtered)
	}
	return pending
}

func (engine *Engine) persistAppliedLock(lock Lock) error {
	encoded, err := EncodeLock(lock)
	if err != nil {
		return err
	}
	if err := writeAtomic(engine.options.LockPath, encoded, 0o644); err != nil {
		return fmt.Errorf("write lockfile: %w", err)
	}
	if engine.options.ProjectRoot == "" {
		return nil
	}
	if err := EnsureRootGitignore(engine.options.ProjectRoot); err != nil {
		return fmt.Errorf("installation succeeded but project metadata needs doctor --repair: %w", err)
	}
	if err := WriteManagedGitignore(engine.options.ProjectRoot, lock); err != nil {
		return fmt.Errorf("installation succeeded but project metadata needs doctor --repair: %w", err)
	}
	return nil
}

func matchingLockSource(lock Lock, source ManifestSource, identity string) *LockSource {
	wanted := append([]string(nil), source.Skills...)
	sort.Strings(wanted)
	for i := range lock.Sources {
		candidate := &lock.Sources[i]
		if candidate.Kind != SourceGit || candidate.Identity != identity || candidate.Repo != source.Repo || candidate.Ref != source.Ref {
			continue
		}
		got := make([]string, len(candidate.Skills))
		for j, skill := range candidate.Skills {
			got[j] = skill.Name
		}
		sort.Strings(got)
		if strings.Join(got, "\x00") == strings.Join(wanted, "\x00") {
			return candidate
		}
	}
	return nil
}

func lockFromResolved(resolved []resolvedSource) Lock {
	lock := Lock{Version: SchemaVersion, Sources: make([]LockSource, len(resolved))}
	for i := range resolved {
		lock.Sources[i] = resolved[i].lock
	}
	return lock
}

// ownedInstalls lists the skill directories in target whose ownership marker
// names this manifest, sorted. Symlinks, files, and unmarked or foreign
// directories are not ours.
func ownedInstalls(installer *installer, target string) ([]string, error) {
	entries, err := os.ReadDir(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if managed, _ := installer.managed(filepath.Join(target, entry.Name()), entry.Name()); managed {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func lockSkillNames(lock Lock) map[string]struct{} {
	names := make(map[string]struct{})
	for _, source := range lock.Sources {
		for _, skill := range source.Skills {
			names[skill.Name] = struct{}{}
		}
	}
	return names
}

func lockSkill(lock Lock, name string) (LockedSkill, bool) {
	for _, source := range lock.Sources {
		for _, skill := range source.Skills {
			if skill.Name == name {
				return skill, true
			}
		}
	}
	return LockedSkill{}, false
}

func selectUpdates(manifest Manifest, selectors []string) (map[int]bool, error) {
	selected := make(map[int]bool)
	if len(selectors) == 0 {
		for i := range manifest.Sources {
			selected[i] = true
		}
		return selected, nil
	}
	matched := make(map[string]bool)
	for i, source := range manifest.Sources {
		identity := source.Path
		if source.Repo != "" {
			identity = source.Repo
		}
		for _, selector := range selectors {
			if selector == identity || slices.Contains(source.Skills, selector) {
				selected[i] = true
				matched[selector] = true
			}
		}
	}
	for _, selector := range selectors {
		if !matched[selector] {
			return nil, &ValidationError{Problem: fmt.Sprintf("update selector %q matches no source or skill", selector)}
		}
	}
	return selected, nil
}

func selectedLocalSources(manifest Manifest, selected map[int]bool) []string {
	var local []string
	for index, source := range manifest.Sources {
		if selected[index] && source.Path != "" {
			local = append(local, source.Path)
		}
	}
	sort.Strings(local)
	return local
}

func lockChanges(oldLock, newLock Lock, selected map[int]bool) []Change {
	var changes []Change
	for index, source := range newLock.Sources {
		if !selected[index] || source.Kind != SourceGit {
			continue
		}
		old := ""
		for _, previous := range oldLock.Sources {
			if previous.Kind == SourceGit && previous.Identity == source.Identity && previous.Ref == source.Ref {
				old = previous.Commit
				break
			}
		}
		if old != source.Commit {
			changes = append(changes, Change{Source: source.Repo, Old: old, New: source.Commit})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Source < changes[j].Source })
	return changes
}
