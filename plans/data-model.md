# Server data model

Status: planned, not started.

## Why

The server's model is a refresh pipeline. `Board.refresh` fetches every source together, gathers the results into a new `fetched`, and `compose` turns that into a `Snapshot`. Both replace the previous ones whole. That shape made sense for a dashboard with three sources and one refresh button, but it now limits most of what is planned next:

- **Updates are all or nothing.** Nothing can update one item, or apply one source's results without the rest. A per-item refresh, a source that reports changes as events, or a session action that only changed one window all have to go through a whole refresh or around it (`LocalChanged` re-composes the last `fetched` with a fresh local scan).
- **Adding a source touches everything.** A new source means new fields on `fetched` and `sources`, a goroutine in `refresh`, its own fallback and its own cache. `plans/cloud-agents.md` adds remote branches, Cursor agents and Claude cloud sessions; CLAUDE.md expects trackers other than Jira, such as GitHub issues. Each would repeat that work.
- **Continuity is patched back in per source.** Because each refresh starts from nothing, whatever must outlive one refresh lives beside the model: `ghData.withFallback` for failed GitHub searches; a clone of `prev.issues` for a failed Jira search; `jiraDetails`, `doneIssues`, `missingIssues`, `unlistedOpen`, `children`, `retryViews`, `retryEpics` and `cachesReset` for Jira; `prev.views` for leftover review PRs. Each has its own rules and tests.
- **Ordering is handled case by case.** `localGen` stops a refresh that scanned before a session action from undoing it. Any new writer (per-item refresh, events) would need the same guard.
- **Every source runs on one schedule.** Local state costs nothing to read but is only rescanned when Jira and GitHub are fetched, so a new worktree or window waits up to `poll_interval` to appear unless taskboard itself made it.
- **The page can only reload.** The snapshot is a single value with a hash, so the page polls `/version` and reloads the whole page. Anything finer, such as pushing changes or updating one row, needs to know what changed.

An example of the cost: on 2026-12-02 GitHub timed out the combined search for over half an hour. Every refresh fell back to the last good results, and a PR merged in that time stayed "Ready to merge", with no way to update just that row.

## Goals

- **Item-level model.** The server holds items (tickets, PRs, worktrees, windows, plans, and later remote sessions and branches) that are updated individually. The snapshot is only what that model looks like when it is sent to a page.
- **Independent sources.** Each source fetches on its own, writes its results when they arrive, and fails on its own. A failed source writes nothing, so what it last wrote stays.
- **Bulk and single updates through one path.** A search that lists hundreds of items and a lookup of one item are both writes to the same model, under the same rules.
- **Order-independent writes.** Every write carries the time its fetch started, and older data never replaces newer data, whichever write finishes last.
- **Source-neutral core.** The store knows nothing about Jira, GitHub, git or tmux. A new source or a second tracker adds a source and possibly an item kind, not changes to the store or the refresh loop.

Non-goals for this plan: changing stage logic, `buildTasks`, the templates, the security model, or how pages poll. Those keep working unchanged on top of the new model; the features that change them get their own plans.

## Model

A `store` owned by `Board`, behind one mutex. Sources fetch outside the lock; only applying their writes and deriving the snapshot happen inside it.

### Items

Items are typed per kind (no `map[string]any`); one generic table type holds each kind, keyed by the kind's identity:

| Kind | Key | Sources today | Later |
|---|---|---|---|
| ticket | tracker + key | Jira search, view, epic children | GitHub issues, other trackers |
| pr | repo with owner + number | GitHub searches, single-PR lookup | |
| worktree | repo + path | `git worktree list` | |
| window | tmux window ID | `tmux list-windows` | |
| plan | path | plans dir scan | |
| remote session, remote branch | provider + ID; repo + branch | | `plans/cloud-agents.md` |

Each record holds the item and provenance:

- **Parts.** Sources can know different parts of the same item: a Jira search returns summary and status but not `updated` or `parent`, which only a view returns; the `openPR` fragment has CI and review requests, `linkPR` has body and author. A kind declares its parts, and a write replaces only the parts its source carries, each stamped with its own fetch time. (For Jira this replaces `jiraDetails`/`applyJiraDetails`.)
- **Tombstones.** A source that looks an item up and finds it gone (a PR lookup returning null, a Jira view returning not found) writes a tombstone with the time it saw that. This replaces `missingIssues`.
- **Freshness.** A record's age is known per part, so a source can decide what to re-fetch (Jira's 24h re-view, today's `cachesReset`) from the record, not from a side cache.

### Collections

A collection is a source's last complete answer to "which items match X": a GitHub search, a JQL search, an epic's children, `git worktree list` for one repo, the tmux window list, one worktree's plans dir. It holds the item keys it returned, when that fetch started, and the time and error of its latest attempt if that failed.

- A successful fetch replaces the collection's keys and upserts each record.
- A failed or incomplete fetch (a search that stopped paging) changes nothing but the failed-attempt fields, so the item set and its age survive, and the header can say how old it is.

This is what replaces "absent from the latest refresh means gone", and the fallback code with it.

### Membership and state

- **Collections decide membership; records decide state.** An item is on the board because a collection lists it or because something references it (below). What it shows comes from its newest record parts. A PR merged after the searches last succeeded is still listed by the open-PR search, but a newer record saying MERGED makes it show as merged.
- **A newer record can narrow a collection, never widen it.** Each collection may declare a predicate for the parts of its query that can be checked on a record: an open-PR search requires state OPEN, a review-requested search requires the request to still name you. The predicate applies only to records newer than the collection, so it only removes what the collection's next fetch would drop. Widening waits for that fetch.
- **References make members.** Items another item points to by key (the ticket a PR branch, worktree or window names, today's `unknownKeys`) are members while the reference exists, and are fetched one by one by their source. This replaces `unlistedOpen` and `doneIssues`.
- **Tombstones hide an item** until a collection fetched after the tombstone lists it again.
- **Relations are derived.** Epic children are the tickets whose `parent` part names the epic, among those its children collection lists or that were fetched after it; this replaces `moveChild`. Joining tickets, PRs, worktrees, windows and plans on the key stays in `buildTasks`.
- **Pruning.** A record that is in no collection and unreferenced for the TTL is dropped; so is a collection whose owner (an epic, a repo removed from the config) is gone.

### Writes

Sources don't touch the store directly. They return writes (collection results, record upserts, tombstones, source errors and notices), and `store.apply` applies a batch atomically under the lock, then derives a new snapshot. Every write carries the fetch start time used for the ordering rule. Session actions use the same path: starting a session writes the new worktree and window it made, so `localGen` and `LocalChanged` go away.

### Sources

A source is a value with a name and up to two operations:

- **bulk**: fetch its collections (and whatever per-item lookups it decides it needs) and return writes. It gets a read-only view of the store, for example the referenced keys it should look up, or record ages.
- **item** (optional): fetch one item by key and return writes.

State that belongs to how a source talks to its backend stays in the source, not the store: GitHub's `ghPause` and rate budget; Jira's changes cursor (`updatedCheck`), full-check time and retry sets; the search definitions. Today's sources become:

- **GitHub**: the six `prSearches` collections with their predicates, and single-PR lookups (also used for leftover review checkouts, replacing `views`).
- **Jira**: open and done JQL collections, epic-children collections, views of referenced and changed tickets. `updateJira`'s decisions stay; their results become writes.
- **Local**: per-repo worktree collections, the window collection, per-worktree plan collections.

### Scheduling

A scheduler runs each source's bulk fetch. The first version runs every source in one cycle on `poll_interval`, exactly as now, so behaviour doesn't change during the migration. Afterwards each source can have its own trigger: local state every few seconds while a page is open, GitHub within its budget, Jira on `poll_interval`. `Refresh` triggers all sources; `Viewed`, idling and `manual_refresh` keep their meaning.

### Snapshot

`derive` builds the existing `Snapshot` from the store: it assembles the `sources` value `buildTasks` takes today, then runs `buildTasks`, `buildEpics`, `attachReviews`, `withoutTaskPRs` and `splitPRLinks` unchanged. Records are copied out, so a published snapshot never shares memory with the store, and the whole board is derived each time (hundreds of items; make it incremental only if it ever shows up in a profile).

- **`Errors`**: one entry per source and collection attempt, replaced when that attempt next completes.
- **`AsOf`**: per source, the oldest fetch time among its collections whose latest attempt failed.
- **`Version`**: still a hash of the output, so a write that changes nothing doesn't reload pages. The store also keeps a revision counter, bumped when a write changes the output, for a later push channel.

## Features this enables

Each gets its own plan or PR; they are listed here to check the model against, not designed in detail.

- **Per-item refresh.** A refresh button per row calls the item operation of each source involved: a Jira view of the ticket and a direct lookup of the PR (about 0.85s and 1 GraphQL point, measured 2026-12-02, against 3s or more for a single search). Writes go through the same ordering rules, so a later failed bulk fetch can't undo it.
- **Cloud agents** (`plans/cloud-agents.md`). Remote branches, Cursor agents and Claude cloud sessions become sources writing remote-branch and remote-session items; `buildTasks` joins them on the key. No new fallback or cache code.
- **Other trackers.** GitHub issues as a second ticket source: the ticket kind carries its tracker, and `findKey` and the join stop assuming Jira.
- **Per-source schedules.** Local changes made outside taskboard (a worktree made by hand, a window closed) appear within seconds.
- **Push to pages.** A server-sent events stream fed by the revision counter in place of `/version` polling, and later row-level updates.
- **Events.** If taskboard is ever reachable by webhooks, or a source offers a change feed, events are just another writer.
- **Persistence.** The store could be saved to disk so a restart shows the last board at once while the first fetches run.

## Migration

One PR each, each leaving the board working and behaviour unchanged until the last.

1. **Store core.** Generic tables, parts, tombstones, collections, predicates, references, `apply` and `derive`, with unit tests. `refresh` still fetches as now and writes the results into the store; `derive` replaces `compose`.
2. **GitHub as a source.** PR records with fragment parts, the six collections, single-PR lookups for review leftovers. Removes `ghData`, `withFallback`, `staleSince`, `views` and the fallen-back-copy handling in `githubResult`.
3. **Jira as a source.** Ticket records with search and view parts, JQL and children collections, references. Removes `jiraDetails`, `applyJiraDetails`, `doneIssues`, `missingIssues`, `unlistedOpen`, `children`, `moveChild`, `cachesReset`.
4. **Local as a source.** Worktree, window and plan collections; session actions write what they made. Removes `fetched`, `lastFetched`, `localGen`, `LocalChanged`.
5. **Scheduler.** Sources on their own triggers, starting with frequent local scans.

Per-item refresh can follow step 2 for PRs and step 3 for tickets.

## Verification

- Store unit tests, pure with no shelling out, at least: an older write after a newer one is ignored, for parts, records and collections; a failed collection keeps its keys and reports its age; a newer record narrows a collection through its predicate and nothing widens one; a reference keeps an item on the board after its collection drops it, and losing the reference removes it; a tombstone hides an item until a newer collection lists it; parts from different sources merge; an epic child moves when a newer parent part names another epic; pruning after the TTL; a session action's write survives a bulk scan that started before it.
- Each migration step ports the tests of the code it removes (`withFallback`, the `githubResult` fallback cases, `moveChild`, `updateJira`, `localGen`) to the store or the source. `buildTasks` and stage tests should not change, since `sources` stays their input.
- Each step checks the board renders the same output as before it (same `Snapshot` for the same fetched data), for example with a test that feeds the old path and the new path identical source results.
- `go vet ./...`, `go test ./...`, gofmt on edited files.

## Open questions

- **Typed tables or generic items?** The plan assumes one Go type per kind on a generic table, which keeps `buildTasks` typed. A generic item with a field map would make new kinds cheaper but lose that.
- **Where the scheduler stops.** Should a source be allowed to schedule its own follow-up fetches (GitHub backing off, Jira re-viewing a changed ticket soon), or does all timing stay in the scheduler?
- **Persistence.** Worth doing at all, and if so as part of the core or later?
- **Collection predicates.** Fine as Go functions per collection, or should a source describe its queries declaratively so other trackers can share them?
