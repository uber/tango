# Design: Incremental Target Graph (ITG)

## Summary

The incremental target graph (ITG) lets Tango build the target graph of a revision from the nearest previously cached graph plus the packages that changed since then, instead of running the whole-repository `deps(//...:all-targets)` Bazel query on every cache miss. It is opt-in per repository with `itg_enabled`, applies only to the native computation strategy, and is invisible to callers: the graph it returns has the same targets, edges and hashes as a full query, and any request it cannot serve is answered by the normal full-query path.

## Problem

A graph-cache miss in the orchestrator runs a whole-repository Bazel query, which takes tens of seconds on the small integration fixture and far longer on a large monorepo. Most misses are a base commit plus a small change, so almost all of that work recomputes targets that did not change. The goal is to make the common case cost roughly one query over the changed packages plus a cache read, while keeping the full query as the always-correct answer.

Non-goals: replacing the full query, supporting changes that Bazel semantics make hard to bound (critical files, extension files, the root package), or changing the wire contract. A repository that does not enable ITG behaves exactly as before.

## Design overview

ITG has two halves. The provider in `core/itg` computes a graph incrementally for a workspace that is already checked out at the revision to analyze, and seeds the cache that the incremental path reads from. The orchestrator decides when to try the provider, records what happened, and runs the normal graph runner whenever the provider declines.

The provider returns either a complete graph or an error. It never returns a partial graph, so the orchestrator can treat any error as "run the full query" without inspecting its cause. The incremental result is converted to the same result type the graph runner produces, so it flows through the same chunking, TGB write and treehash-keyed caching as a full-query result.

## Request flow

The orchestrator first checks out the base revision, applies change requests, derives the treehash and reads the treehash-keyed graph cache. Only on a miss does computation start, and ITG is considered only inside that step.

1. ITG is attempted when the repository enables it, the strategy is native (or unset), and the request has no per-request exclusion regexes. Exclusions change hashes in a way a cached base graph does not reflect, so those requests always use the full query.
2. The provider resolves the commit time of the base SHA, fetching the commit from the remote if the workspace lacks it, and asks the cache for the entry with the largest commit time at or before that time. No entry means a cold cache and the provider declines.
3. The change analyzer diffs the cached commit against `HEAD`. Because the workspace is already at the base plus any change requests, one range covers both the gap between the cached commit and the base commit and the change requests. The diff is validated before the cached graph is downloaded so unsupported changes decline cheaply.
4. The cached graph download starts in the background while the provider resolves git blob hashes and maps the changed files to packages. The download is cancelled if the provider returns early.
5. If any package changed, one Bazel query covers all of them, joined into a single union of package patterns. If none changed, the cached graph is reused as is.
6. The cached graph is updated with the query result: changed and added targets are upserted, targets from deleted packages are removed, and the hashes of every affected target and its reverse dependencies are recomputed.
7. The result is converted to a graph result and returned. The orchestrator records the outcome, logs requests served incrementally, and continues with the standard write path.

When the provider declines, the orchestrator runs the graph runner for the selected strategy exactly as it did before ITG existed.

## Change classification

The change analyzer classifies each changed file as a regular file, a BUILD file, an extension (`.bzl`) file, a critical file, or an ignored file, and reduces the whole diff to one complexity level.

- **Supported:** no change, regular-file modifications only, or changes that require re-parsing some packages.
- **Unsupported, so the full query runs:** any critical file (`WORKSPACE`, `MODULE.bazel` and its lock file, `.bazelrc`, `go.mod`, `go.sum`, `nogo.json`) and any `.bzl` file, because those can affect every package that loads them.

Within a supported diff, the provider maps files to packages to re-query:

- A changed BUILD file marks its own package. Adding a BUILD file also marks the containing package, because the new package carves targets out of it. Deleting one marks the containing package only when the directory still exists.
- A changed regular file marks the package that contains it. Modified files that match the repository's excluded-file patterns are skipped. Deleted source files are also recorded so their source targets are removed.
- Packages that were deleted are not queried.
- If the root package ends up marked, the provider declines. This is deliberately conservative: a root package that globs recursively can gain or lose files whenever a nested package appears or disappears.

A consequence of the last rule is that adding a new package whose nearest ancestor package is the root always needs a full query. In a repository with a root BUILD file this covers most "new package" changes under directories that are not themselves packages.

## Cache

The ITG cache is separate from the TGB graph cache. It stores one optimized graph per base commit, serialized with gob, under an `itg/` prefix in the same storage backend, scoped by repository ID. Entries are keyed by commit time and SHA and grouped by commit date so they can be listed and searched without a database. Finding the nearest entry lists all keys for the repository and takes the floor by commit time. Writes skip the upload if the key already exists, so concurrent seeders converge on the same entry.

The cache is written only for builds with no change requests, because only those produce the graph of a default-branch commit. After any successful computation on such a build, full or incremental, the orchestrator stores the result as the base graph for that base SHA, in the background and best-effort, using the application context so a client disconnect does not abort the write. A write for a commit that is already cached is skipped. Builds with change requests never write, so a request with change requests is always computed relative to the nearest base commit that some earlier request seeded. The cost of an incremental request therefore grows with the distance from that commit until a newer base commit is requested and seeded.

## Correctness

The central requirement is that an incremental graph is indistinguishable from a full one. Several choices exist only to guarantee that.

- The Bazel query flags are shared with the full-query graph runner, because a flag that changes the shape of the query result changes target hashes.
- Git blob hashes come from the same source as the full-query path, so a source file hashes the same either way.
- The hasher uses the repository's full-hash repositories, excluded-file patterns and Bzlmod setting.
- Hash recomputation follows the same traversal order as full hashing, including how cycles are broken, so cyclic targets get the same hashes.
- The all-targets-file hashes are filled in the way the full path does. Without them, comparing an incremental graph with a full one would report every target as changed.
- Targets in the incremental result carry string-typed attributes, matching the full-query result.

The integration test seeds the base revision, builds a head revision that edits one source file, asserts the head request was served incrementally, and compares its targets and edges with a server that has ITG off.

## Failure handling

ITG is a best-effort optimization, so it never turns into a request failure. A provider that cannot be constructed, a cold cache, a cache read error, an unsupported change, a failed Bazel query or a failed graph update all end the same way: the orchestrator uses the full query. Whenever the provider returns an error, the orchestrator logs it as a warning with the error and the attempt duration before falling back, so the reason a request went to the full query is visible per request. A provider that cannot be constructed and seeding errors are logged and dropped in the same way.

## Observability

Metrics are emitted under the get-target-graph operation and tagged with the repository. A counter records every request for which ITG was attempted. Two duration histograms keep the outcomes separate. The compute duration records how long the incremental path took, only for requests it served. The fallback duration records how long an attempt took before it failed and the full query ran instead. The full query's own duration is not included in either, because the regular compute step already measures it. Requests served incrementally produce an info log with the target count and duration, and declined attempts produce a warning log with the error. The hit rate is the compute samples divided by the counter, and the fallback samples show how much time a declined attempt adds to a request that still needs a full query.

## Configuration

`itg_enabled` on the repository configuration turns ITG on for that repository. It defaults to false and has no environment variable or shadow mode. The provider reuses existing repository settings and adds none of its own: Bazel command and startup and extra arguments, query timeout, excluded files, full-hash repositories, all-targets files and the Bzlmod flag.

## Risks and open questions

- **Cache identity does not cover configuration.** The ITG cache key is repository, commit time and SHA. It does not include excluded files, Bazel arguments, hashing configuration or a schema version, so a configuration or algorithm change can leave stale base graphs that produce wrong hashes. This also sits outside the shared cache-key helpers that the other artifacts use. Options are to fold a configuration fingerprint and a schema version into the key, or to document an invalidation procedure.
- **No eviction.** Entries are never removed, and finding the nearest entry lists every key for the repository, so the cost of each lookup grows with the number of seeded commits.
- **Distance from the seed.** Only base commits that some request actually asked for are written, so a long gap between requested base commits makes every request diff and re-query more. Seeding on a schedule, for example from the default branch head, would bound that.
- **Conservative root rule.** The root-package rule sends many legitimate changes to the full query. Narrowing it to roots that can actually contain the new package's files would raise the hit rate but is a correctness-sensitive change and needs its own tests against real repositories.
- **No decline reason in metrics.** The decline reason is only in the warning log, not a tag on the metric, so aggregating why requests go to the full query means searching logs. A reason tag would need a bounded set of values.
- **Fire-and-forget seeding.** The background seed is not tracked, so shutdown can interrupt it. This matches the other best-effort cache writes, which are safe to repeat.
- **Single-fixture evidence.** The end-to-end check runs against one small fixture. Hit rate and latency on a large repository are unmeasured.
