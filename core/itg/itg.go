// Copyright (c) 2026 Uber Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package itg implements the incremental target graph provider. It avoids a
// full `bazel query deps(//...:all-targets)` by loading the nearest cached
// graph at or before the base commit and re-querying only the packages that
// changed since then.
//
// The workspace is already checked out to the revision being computed, so the
// provider never checks anything out.
package itg

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	buildpb "github.com/bazelbuild/buildtools/build_proto"
	"github.com/uber/tango/config"
	"github.com/uber/tango/core/bazel"
	"github.com/uber/tango/core/git"
	"github.com/uber/tango/core/itg/cache"
	"github.com/uber/tango/core/itg/changeanalyzer"
	"github.com/uber/tango/core/itg/graph"
	"github.com/uber/tango/core/itg/workspaceutils"
	"github.com/uber/tango/core/targethasher"
	"go.uber.org/zap"
)

// File-classification patterns. A .bzl file is classified by the analyzer as
// an extension file, which is an unsupported complexity: a .bzl edit can
// affect every package that loads it, so it always requires a full query.
var (
	// _buildFilePatterns match files whose package must be re-queried.
	_buildFilePatterns = []string{`(^|/)BUILD(\.bazel)?$`}

	// _criticalFilePatterns match files that invalidate the whole graph.
	_criticalFilePatterns = []string{
		`^WORKSPACE$`,
		`^WORKSPACE\.bzlmod$`,
		`^MODULE\.bazel(\.lock)?$`,
		// A Bazel upgrade changes the query output of most rules (their
		// $rule_implementation_hash), so a graph cached under the old version
		// must not be patched with packages re-queried under the new one.
		`^\.bazelversion$`,
		`^\.bazelrc$`,
		`(^|/)bazelrc$`,
		`^go\.mod$`,
		`^go\.sum$`,
		`^nogo\.json$`,
		`^\.claude/.*$`,
	}
)

// _targetRef is the ref the graph is computed for. The workspace is already
// checked out to it, so the provider never checks anything out.
const _targetRef = "HEAD"

// _maxReportedPaths bounds how many offending paths an unsupported-change
// error lists, so a large diff cannot produce an unbounded error message.
const _maxReportedPaths = 10

// _baseQueryArgs are the bazel query flags shared with the full-query path in
// graphrunner.nativeGraphRunner.Compute. A flag that changes the shape of the
// query proto changes the resulting target hashes, so they must stay in sync.
var _baseQueryArgs = []string{"--order_output=no", "--proto:locations", "--noproto:default_values"}

// Provider computes target graphs incrementally.
type Provider interface {
	// GetResult returns the target graph of the checked-out workspace, built by
	// applying the changes since the nearest cached graph at or before
	// req.BaseSha. It returns an error, never a partial result, when the change
	// cannot be applied incrementally, so callers can run a full query instead.
	GetResult(ctx context.Context, req GetResultRequest) (targethasher.Result, error)

	// SeedCache stores a full-query result so later runs have a base to build
	// on. Without it the cache stays cold and GetResult never succeeds.
	SeedCache(ctx context.Context, req SeedCacheRequest) error
}

// ResultPutter is an optional interface a cache.Cache may implement to store a
// full-query result directly. SeedCache uses it when available, which skips
// building the whole OptimizedGraph (expensive for graphs with millions of
// targets) and encodes straight from the Result.
type ResultPutter interface {
	// PutResult stores result under key.
	PutResult(ctx context.Context, result targethasher.Result, key cache.Key) error
}

// GetResultRequest contains the parameters for GetResult.
type GetResultRequest struct {
	// BaseSha is a commit on the default branch used to locate the nearest
	// cached graph.
	BaseSha string
	// Remote is the git remote BaseSha is fetched from when the workspace does
	// not have it.
	Remote string
}

// SeedCacheRequest contains the parameters for SeedCache.
type SeedCacheRequest struct {
	// BaseSha is the default-branch commit whose graph is being seeded.
	BaseSha string
	// Remote is the git remote BaseSha is fetched from when the workspace does
	// not have it.
	Remote string
	// Result is the full-query result of BaseSha with no change requests and
	// no per-request exclusions. Must not be mutated while SeedCache runs.
	Result targethasher.Result
}

// Params contains the dependencies for creating a Provider.
type Params struct {
	// Git operates on the workspace at WorkspacePath.
	Git git.Interface
	// Bazel queries the workspace at WorkspacePath.
	Bazel bazel.Bazel
	// Cache stores optimized graphs.
	Cache cache.Cache
	// CacheNamespace scopes cache entries to one repository.
	CacheNamespace string
	// WorkspacePath is the absolute path to the bazel workspace root.
	WorkspacePath string
	// RepositoryConfig supplies the bazel and hashing settings that must match
	// the full-query path so an incremental graph is comparable to a full one.
	RepositoryConfig config.RepositoryConfig
	// BuildFilePatterns override the default build-file patterns: files
	// matching any of them cause their package to be re-queried. Nil uses the
	// defaults.
	BuildFilePatterns []string
	// CriticalFilePatterns override the default critical-file patterns: a
	// change to a matching file invalidates the whole graph and forces a full
	// query. Nil uses the defaults.
	CriticalFilePatterns []string
	// IgnoredFilePatterns are files skipped entirely. Nil ignores none.
	IgnoredFilePatterns []string
	// Logger receives the per-call timing summaries. Nil disables logging.
	Logger *zap.Logger
}

type provider struct {
	git           git.Interface
	bazel         bazel.Bazel
	cache         cache.Cache
	namespace     string
	analyzer      changeanalyzer.Analyzer
	workspacePath string
	cfg           config.RepositoryConfig
	excludedRx    []*regexp.Regexp
	useBzlmod     bool
	logger        *zap.Logger
}

var _ Provider = (*provider)(nil)

// New creates a Provider.
func New(p Params) (Provider, error) {
	switch {
	case p.WorkspacePath == "":
		return nil, errors.New("workspace path is required")
	case p.Git == nil:
		return nil, errors.New("git client is required")
	case p.Bazel == nil:
		return nil, errors.New("bazel client is required")
	case p.Cache == nil:
		return nil, errors.New("cache is required")
	}

	buildPatterns := p.BuildFilePatterns
	if buildPatterns == nil {
		buildPatterns = _buildFilePatterns
	}
	criticalPatterns := p.CriticalFilePatterns
	if criticalPatterns == nil {
		criticalPatterns = _criticalFilePatterns
	}
	logger := p.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	analyzer, err := changeanalyzer.NewAnalyzer(p.Git, changeanalyzer.Config{
		BuildFilePatterns:    buildPatterns,
		CriticalFilePatterns: criticalPatterns,
		IgnoredFilePatterns:  p.IgnoredFilePatterns,
	})
	if err != nil {
		return nil, fmt.Errorf("creating change analyzer: %w", err)
	}

	excludedRx := make([]*regexp.Regexp, 0, len(p.RepositoryConfig.ExcludedFiles))
	for _, pattern := range p.RepositoryConfig.ExcludedFiles {
		rx, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("compiling excluded file pattern %q: %w", pattern, err)
		}
		excludedRx = append(excludedRx, rx)
	}

	return &provider{
		git:           p.Git,
		bazel:         p.Bazel,
		cache:         p.Cache,
		namespace:     p.CacheNamespace,
		analyzer:      analyzer,
		workspacePath: p.WorkspacePath,
		cfg:           p.RepositoryConfig,
		excludedRx:    excludedRx,
		useBzlmod:     p.RepositoryConfig.BzlmodEnabled == nil || *p.RepositoryConfig.BzlmodEnabled,
		logger:        logger,
	}, nil
}

// GetResult incrementally computes the target graph of the workspace.
func (p *provider) GetResult(ctx context.Context, req GetResultRequest) (targethasher.Result, error) {
	g, err := p.getGraph(ctx, req)
	if err != nil {
		return targethasher.Result{}, err
	}
	return toResult(g), nil
}

// getGraph incrementally computes the graph at HEAD.
//
// Every stage is timed and reported on one summary line when it returns, on the
// failure paths as well as the success one, so a fallback to the full query can
// be attributed to the stage that caused it. The line is not an error: a cold
// cache or an unsupported change is an expected fallback, and the caller
// decides how to report it.
func (p *provider) getGraph(ctx context.Context, req GetResultRequest) (_ *graph.OptimizedGraph, retErr error) {
	// Resolved only to identify the computed commit in the summary line, so it
	// is skipped when nothing would log it (no extra git call for callers that
	// pass no Logger). Best-effort: a failure here must not fail the
	// incremental path.
	targetSha := _targetRef
	if p.logger.Core().Enabled(zap.InfoLevel) {
		if sha, err := p.git.RevParse(ctx, _targetRef); err == nil {
			targetSha = sha
		}
	}

	overallStart := time.Now()
	timings := &stepTimings{}
	defer func() {
		fields := append([]zap.Field{
			zap.String("base_sha", req.BaseSha),
			zap.String("target_ref", _targetRef),
			zap.String("target_sha", targetSha),
		}, timings.fields...)
		fields = append(fields, zap.Duration("total", time.Since(overallStart)))
		if retErr != nil {
			fields = append(fields, zap.Error(retErr))
			p.logger.Info("Incremental graph timings (aborted)", fields...)
			return
		}
		p.logger.Info("Incremental graph timings", fields...)
	}()

	start := time.Now()
	baseCommitSecond, err := p.commitTimeSecond(ctx, req.Remote, req.BaseSha)
	timings.record("resolve_base_commit", start)
	if err != nil {
		return nil, err
	}

	start = time.Now()
	cacheKey, err := p.cache.FloorKey(ctx, p.namespace, baseCommitSecond)
	timings.record("cache_floor_key", start)
	if err != nil {
		return nil, fmt.Errorf("searching for cached graph: %w", err)
	}
	if cacheKey == cache.EmptyKey {
		return nil, errors.New("no cached graph at or before the base commit")
	}
	timings.note(zap.String("cache_base_sha", cacheKey.BaseSha))
	timings.note(zap.Bool("cache_exact_match", cacheKey.BaseSha == req.BaseSha))

	// Diff from the cached commit to HEAD. The workspace is already at base
	// plus any change requests, so one range covers the gap to the base
	// commit and the change requests together. Validate it before downloading
	// the cached graph so unsupported changes bail out cheaply.
	start = time.Now()
	analysis, err := p.analyzer.AnalyzeChange(ctx, &changeanalyzer.AnalyzeChangeRequest{
		BaseRef:   cacheKey.BaseSha,
		TargetRef: _targetRef,
	})
	timings.record("analyze_change", start)
	if err != nil {
		return nil, fmt.Errorf("analyzing changes from %s to HEAD: %w", cacheKey.BaseSha, err)
	}
	timings.note(zap.Int("changed_file_count", len(analysis.Changes)))
	if !isSupportedChangeComplexity(analysis.ChangeComplexity) {
		return nil, p.unsupportedChangeError(cacheKey.BaseSha, analysis)
	}

	// Load the cached graph concurrently with the bazel query: it is the most
	// expensive step and is independent of the query. Cancelled on return so an
	// early failure does not leave the download running.
	cacheCtx, cancelCache := context.WithCancel(ctx)
	defer cancelCache()
	awaitCache := p.loadCache(cacheCtx, cacheKey, timings)

	// Resolve git blob hashes the same way the full-query path does; otherwise
	// the same source file hashes differently depending on the path taken.
	start = time.Now()
	knownHashes, err := p.git.FileHashes(ctx, _targetRef)
	timings.record("git_file_hashes", start)
	if err != nil {
		return nil, fmt.Errorf("reading file hashes at HEAD: %w", err)
	}

	start = time.Now()
	input, err := p.parseChanges(analysis.Changes)
	timings.record("parse_changes", start)
	if err != nil {
		return nil, err
	}
	if input.ChangedPkgs.Contains("") {
		return nil, errors.New("root package changed, full query required")
	}

	toQuery := packagesToQuery(input)
	timings.note(zap.Int("queried_package_count", len(toQuery)))
	if len(toQuery) == 0 {
		g, err := awaitCache()
		if err != nil {
			return nil, err
		}
		p.populateAllTargetsFileHashes(g, knownHashes)
		timings.note(zap.Int("target_count", len(g.OptimizedTargets)))
		return g, nil
	}

	start = time.Now()
	resp, err := p.bazel.ExecuteQuery(ctx, &bazel.QueryRequest{
		Query:          strings.Join(toQuery, " + "),
		StartupOptions: p.cfg.BazelStartupOptions,
		AdditionalArgs: slices.Concat(_baseQueryArgs, p.cfg.BazelExtraArgs),
	})
	timings.record("bazel_query", start)
	if err == nil && resp.Result == nil {
		err = errors.New("nil query result")
	}
	if err != nil {
		return nil, fmt.Errorf("running bazel query over %d packages: %w", len(toQuery), err)
	}

	g, err := awaitCache()
	if err != nil {
		return nil, err
	}

	input.QueryResult = resp.Result
	hasher := targethasher.NewSourceHasher(targethasher.Params{
		WorkspaceRoot: p.workspacePath,
		HashConfig: targethasher.HashConfig{
			KnownSourceHashes: knownHashes,
			FullHashRepos:     p.cfg.FullHashRepos,
			ExcludedRegex:     p.cfg.ExcludedFiles,
			UseBzlmod:         p.useBzlmod,
		},
	})
	start = time.Now()
	err = g.UpdateGraph(ctx, hasher, input)
	timings.record("update_graph", start)
	if err != nil {
		return nil, fmt.Errorf("updating graph: %w", err)
	}
	p.populateAllTargetsFileHashes(g, knownHashes)
	timings.note(zap.Int("target_count", len(g.OptimizedTargets)))
	return g, nil
}

// loadCache starts loading the graph for key in the background and returns a
// function that waits for it.
//
// The wait function records cache_get as the time the load itself took, not
// the time spent waiting, and must be called from the goroutine that owns
// timings.
func (p *provider) loadCache(ctx context.Context, key cache.Key, timings *stepTimings) func() (*graph.OptimizedGraph, error) {
	type loaded struct {
		graph *graph.OptimizedGraph
		dur   time.Duration
		err   error
	}
	ch := make(chan loaded, 1)
	start := time.Now()
	go func() {
		// ITG is best-effort, and a panic here would crash the process because
		// no caller can recover it. Report it as an error so the orchestrator
		// falls back to the full query.
		defer func() {
			if r := recover(); r != nil {
				ch <- loaded{dur: time.Since(start), err: fmt.Errorf("panic loading cached graph: %v", r)}
			}
		}()
		g, err := p.cache.Get(ctx, key)
		ch <- loaded{graph: g, dur: time.Since(start), err: err}
	}()
	return func() (*graph.OptimizedGraph, error) {
		l := <-ch
		timings.fields = append(timings.fields, zap.Duration("cache_get", l.dur))
		if l.err != nil {
			return nil, fmt.Errorf("loading cached graph: %w", l.err)
		}
		timings.note(zap.Int("cached_target_count", len(l.graph.OptimizedTargets)))
		return l.graph, nil
	}
}

// SeedCache stores req.Result as the base graph for req.BaseSha. The cache
// skips the write when the commit is already cached.
func (p *provider) SeedCache(ctx context.Context, req SeedCacheRequest) error {
	if len(req.Result.Targets) == 0 {
		return errors.New("SeedCache requires a non-empty Result")
	}

	overallStart := time.Now()
	timings := &stepTimings{}

	start := time.Now()
	commitSecond, err := p.commitTimeSecond(ctx, req.Remote, req.BaseSha)
	timings.record("resolve_base_commit", start)
	if err != nil {
		return err
	}

	key := cache.Key{
		Remote:               p.namespace,
		BaseCommitTimeSecond: commitSecond,
		BaseSha:              req.BaseSha,
	}

	start = time.Now()
	if rp, ok := p.cache.(ResultPutter); ok {
		err = rp.PutResult(ctx, req.Result, key)
		timings.record("cache_put_result", start)
	} else {
		optimized := graph.OptimizeGraph(req.Result.Targets)
		optimized.AllTargetsFileHashes = req.Result.AllTargetsFileHashes
		timings.record("build_graph", start)

		start = time.Now()
		err = p.cache.Put(ctx, optimized, key)
		timings.record("cache_put", start)
	}

	fields := append([]zap.Field{
		zap.String("base_sha", req.BaseSha),
		zap.Int("target_count", len(req.Result.Targets)),
	}, timings.fields...)
	fields = append(fields, zap.Duration("total", time.Since(overallStart)))
	p.logger.Info("Incremental cache seed timings", fields...)

	return err
}

// unsupportedChangeError explains why ITG cannot apply the change from the
// cached commit. A bare complexity value does not tell an operator which file
// forced the full query, so the error names the offending paths: extension
// (.bzl) files for an unclassified change, critical files for a change that
// needs a full calculation. The "unsupported change complexity from cache"
// prefix is stable for anything matching on it.
func (p *provider) unsupportedChangeError(cacheSha string, analysis *changeanalyzer.AnalyzeChangeResponse) error {
	var (
		label string
		want  changeanalyzer.FileCategory
	)
	switch analysis.ChangeComplexity {
	case changeanalyzer.UnknownComplexity:
		label, want = "extension files", changeanalyzer.ExtensionFile
	case changeanalyzer.FullCalculationRequired:
		label, want = "critical files", changeanalyzer.CriticalFile
	}

	var paths []string
	if label != "" {
		for _, change := range analysis.Changes {
			if p.analyzer.GetFileCategory(change.Path) == want {
				paths = append(paths, change.Path)
			}
		}
	}

	base := fmt.Sprintf("unsupported change complexity from cache %s to %s: %v", cacheSha, _targetRef, analysis.ChangeComplexity)
	if len(paths) == 0 {
		return errors.New(base)
	}
	shown := paths
	if len(shown) > _maxReportedPaths {
		shown = shown[:_maxReportedPaths]
	}
	detail := fmt.Sprintf("%s: %s", label, strings.Join(shown, ", "))
	if more := len(paths) - len(shown); more > 0 {
		detail += fmt.Sprintf(" (and %d more)", more)
	}
	return fmt.Errorf("%s (%s)", base, detail)
}

// stepTimings accumulates how long each stage of one call took, so the cost of
// a computation can be attributed from a single log line instead of by
// correlating scattered timestamps. Stages that did not run are absent.
//
// Not safe for concurrent use; one instance belongs to one call.
type stepTimings struct {
	fields []zap.Field
}

// record notes the time elapsed since start under name.
func (t *stepTimings) record(name string, start time.Time) {
	t.fields = append(t.fields, zap.Duration(name, time.Since(start)))
}

// note adds a non-duration field (a count, a sha) to the summary line.
func (t *stepTimings) note(field zap.Field) {
	t.fields = append(t.fields, field)
}

// commitTimeSecond resolves the commit timestamp of sha, fetching it first if
// the workspace does not already have the commit.
func (p *provider) commitTimeSecond(ctx context.Context, remote, sha string) (int64, error) {
	if _, err := p.git.RevParse(ctx, sha+"^{commit}"); err != nil {
		if fetchErr := p.git.Fetch(ctx, remote, sha); fetchErr != nil {
			return 0, fmt.Errorf("fetching base sha %s: %w", sha, fetchErr)
		}
	}
	second, err := p.git.GetCommitTimeSecond(ctx, sha)
	if err != nil {
		return 0, fmt.Errorf("getting commit time for sha %s: %w", sha, err)
	}
	return second, nil
}

// populateAllTargetsFileHashes sets AllTargetsFileHashes on g the way the full
// query path does: the hex git blob hash of each configured file, or "" when
// the file is absent. Without it, comparing an incremental graph against a
// full one reports every target as changed.
func (p *provider) populateAllTargetsFileHashes(g *graph.OptimizedGraph, knownHashes map[string][]byte) {
	if len(p.cfg.AllTargetsFiles) == 0 {
		return
	}
	hashes := make(map[string]string, len(p.cfg.AllTargetsFiles))
	for _, f := range p.cfg.AllTargetsFiles {
		hashes[f] = hex.EncodeToString(knownHashes[f])
	}
	g.AllTargetsFileHashes = hashes
}

// parseChanges maps each changed file to the package that must be re-queried.
func (p *provider) parseChanges(changes []git.DiffEntry) (graph.UpdateGraphInput, error) {
	deletedSrcFiles := graph.NewStringSet()
	changedPkgs := graph.NewStringSet()
	deletedPkgs := graph.NewStringSet()

	for _, change := range changes {
		status := changeanalyzer.ChangedFileStatus(change.Status)
		switch p.analyzer.GetFileCategory(change.Path) {
		case changeanalyzer.BuildFile:
			pkg := filepath.Dir(change.Path)
			if pkg == "." {
				pkg = ""
			}

			if status == changeanalyzer.Added || status == changeanalyzer.Modified {
				changedPkgs.Insert(pkg)
			} else {
				deletedPkgs.Insert(pkg)
			}

			shouldAddParent, err := p.shouldAddParentPkg(status, pkg)
			if err != nil {
				return graph.UpdateGraphInput{}, fmt.Errorf("determine if should handle parent package: %w", err)
			}
			if !shouldAddParent {
				continue
			}
			parentPkg, err := workspaceutils.GetContainingPackage(p.workspacePath, pkg)
			if errors.Is(err, workspaceutils.ErrParentPackageNotExist) {
				continue
			}
			if err != nil {
				return graph.UpdateGraphInput{}, fmt.Errorf("getting parent package: %w", err)
			}
			changedPkgs.Insert(parentPkg)

		case changeanalyzer.RegularFile:
			if status == changeanalyzer.Modified && strings.Contains(change.Path, "/") &&
				p.isExcludedFile(workspaceutils.RelFilePathToTargetName(change.Path)) {
				continue
			}
			parentPkg, err := workspaceutils.GetContainingPackage(p.workspacePath, change.Path)
			if err != nil && !errors.Is(err, workspaceutils.ErrParentPackageNotExist) {
				return graph.UpdateGraphInput{}, fmt.Errorf("getting parent package: %w", err)
			}
			if err == nil {
				changedPkgs.Insert(parentPkg)
			}
			if status == changeanalyzer.Deleted && strings.Contains(change.Path, "/") {
				deletedSrcFiles.Insert(workspaceutils.RelFilePathToTargetName(change.Path))
			}

		case changeanalyzer.IgnoredFile:
			if status == changeanalyzer.Deleted {
				if parentPkg, err := workspaceutils.GetContainingPackage(p.workspacePath, change.Path); err == nil {
					changedPkgs.Insert(parentPkg)
				}
			}
		}
	}

	return graph.UpdateGraphInput{
		DeletedSrcFiles: deletedSrcFiles,
		ChangedPkgs:     changedPkgs,
		DeletedPkgs:     deletedPkgs,
		WorkspaceRoot:   p.workspacePath,
		FullHashRepos:   graph.NewStringSet(p.cfg.FullHashRepos...),
		UseBzlmod:       p.useBzlmod,
		ExcludedRegex:   p.excludedRx,
	}, nil
}

// shouldAddParentPkg reports whether the package containing pkg also needs
// re-querying: adding a BUILD file carves targets out of the parent package,
// and deleting one folds them back in, but only if the directory still exists.
func (p *provider) shouldAddParentPkg(status changeanalyzer.ChangedFileStatus, pkg string) (bool, error) {
	switch status {
	case changeanalyzer.Added:
		return true, nil
	case changeanalyzer.Deleted:
		_, err := os.Stat(filepath.Join(p.workspacePath, pkg))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	default:
		return false, nil
	}
}

func (p *provider) isExcludedFile(file string) bool {
	for _, rx := range p.excludedRx {
		if rx.MatchString(file) {
			return true
		}
	}
	return false
}

func isSupportedChangeComplexity(complexity changeanalyzer.ChangeComplexity) bool {
	return complexity == changeanalyzer.NoChange ||
		complexity == changeanalyzer.RegularFilesModificationOnly ||
		complexity == changeanalyzer.ReparsePackagesNeeded
}

// packagesToQuery returns the bazel target patterns for every changed package
// that still exists.
func packagesToQuery(input graph.UpdateGraphInput) []string {
	toQuery := make([]string, 0, len(input.ChangedPkgs))
	for pkg := range input.ChangedPkgs {
		if input.DeletedPkgs.Contains(pkg) {
			continue
		}
		toQuery = append(toQuery, workspaceutils.PkgNameToTargetName(pkg))
	}
	sort.Strings(toQuery)
	return toQuery
}

// sortNamesByLabel sorts names by (package, name), matching the order the TGB
// encoder uses.
func sortNamesByLabel(names []string) {
	split := func(label string) (string, string) {
		if i := strings.LastIndex(label, ":"); i >= 0 {
			return label[:i], label[i+1:]
		}
		return "", label
	}
	sort.Slice(names, func(i, j int) bool {
		pi, ni := split(names[i])
		pj, nj := split(names[j])
		if pi != pj {
			return pi < pj
		}
		return ni < nj
	})
}

// toResult converts g to a targethasher.Result so it can go
// through the same mapper.ResultToGraphChunks and storage pipeline as a
// full-query result.
func toResult(g *graph.OptimizedGraph) targethasher.Result {
	names := make([]string, 0, len(g.OptimizedTargets))
	targets := make(map[string]*targethasher.Target, len(g.OptimizedTargets))
	for id := range g.OptimizedTargets {
		t := g.OptimizedTargetToTarget(id)
		for _, attr := range t.Attributes {
			tp := buildpb.Attribute_STRING
			attr.Type = &tp
		}
		targets[t.Name] = &t
		names = append(names, t.Name)
	}
	sortNamesByLabel(names)
	return targethasher.Result{
		Targets:              targets,
		TargetNames:          names,
		AllTargetsFileHashes: g.AllTargetsFileHashes,
	}
}
