# Translation service

`internal/translation` owns server-only configuration, the bounded completion
client, the two-lane request queue, name protection and language detection.
`httpapi/content_translation*.go` resolves readable public fields;
`translation_runtime.go` composes them with the model and the scheduler. The React
`features/translation` entry owns the administrator form and its typed API, while
`components/content-translation` renders translated public text.

## API and persistence

Administrator routes require `sources:write`:

- `GET /api/settings/translation` returns `baseUrl`, `model`, `hasApiKey`,
  `apiKeyMask`, `timeoutSeconds`, `disableThinking`, `concurrency`, `queueLimit`,
  `maxEntries`, `cacheBytes` and `minFreeBytes`.
- `PATCH /api/settings/translation` accepts optional `baseUrl`, `model`, `apiKey`,
  `timeoutSeconds`, `disableThinking` and the five resource limits above. An omitted key is preserved and an
  empty string clears it. The response uses the same redacted projection as GET.
- `POST /api/settings/translation/test` accepts `text` and `targetLanguage`
  (`zh-Hans`, `en`, `ja` or `ko`). It returns complete plain text, the configured
  model name, template version and elapsed milliseconds.
- `GET /api/settings/translation/runtime` returns nonzero per-language counts
  from the same effective-corpus snapshot as its prefill view, plus the soft byte
  budget and queue counters. Historical text and display-only fields are excluded.
- `GET /api/content-translations/version` returns the opaque `version` string
  the translation responses embed. It is readable by any `library:read` caller
  and lets the browser reject a cached row from another model, endpoint,
  reasoning switch or prompt template before the first translation of a
  session. Each successful single-field or batch item carries the `version`
  of the configuration snapshot used to generate or retrieve its text. A settings
  change during generation cannot relabel an earlier model's answer. Batch items
  may carry different versions when a configuration changes while they start.
  Trial responses report their model and template separately.
- `GET /api/settings/translation/prefill` returns the durable prefill cursor,
  per-language coverage (`rows`, `native`, `model`, `missing`, `stale`,
  `failed`, `retry`), the night-window flag, the recent rate and the last error.
  The Traditional display row (`zh-Hant`) also includes `derived` when current
  Simplified rows supply coverage.
  `POST` the same route with `{"status":"running"|"paused"}` pauses or resumes
  the pass.
- `POST /api/content-translations/batch` accepts a display `language` and up to
  200 items, each with a client `key` and the same selector as the single
  endpoint, including `code`. Every item reports its own `status` and `code`;
  one failure does not cancel the rest, and an unknown code reports `not_found`
  rather than a source outage.

Configuration is persisted transactionally in `app_setting.translation_service`.
The secret is stored with the other private server data; it is not encrypted by
the application. It is absent from runtime settings and public responses. No
translation text or result is retained by the trial endpoint. Interface language
and metadata language preferences are independent of trial input.

`translation.NewStore(db).Load(ctx)` returns the private `Config` for a trusted
server-side caller. `Update(ctx, Patch)` returns only redacted `Settings`.
`translation.Translate(ctx, client, cfg, Input)` performs the completion; its
caller must provide the configured-origin policy client. Callers must never
serialize `Config` into an API response.

## Public content

`POST /api/content-translations` requires an authenticated account with
`library:read`. It accepts a resource selector (`workId`, a persisted `code`, or
remote `sourceId` plus `code`), `field` (`title`, `description`, `tag`, `directory`; a
remote work listing has no description, so `sourceId` with `description` is rejected as
invalid input),
`text`, and metadata `language` (`origin`, `zh-cn`, `zh-tw`, `en-us`, `ja-jp`,
`ko-kr`). `mediaId` and `path` narrow directory selection. Numeric `workId`
preserves the selected edition and does not require a product code.
`catalogEntryId` selects a source catalog entry without falling back to another
resource. Its title is checked against the stored entry title; directory fields
require the exact real relative `path` and its stored display title. The shared
catalog loaders recheck source enabled/type and Demo restrictions before cache
lookup. Source-backed entries also pass the published-generation file admission
rule; a retained missing record keeps its existing exception. Series titles use
the detail route's readable membership, including restored parent/episode works,
before native, authored or cached text can answer. Content reads do not register
works or download media.

The server reloads the selected public field and verifies the exact text before
reading cache or generating. Changed text returns 409; missing content returns
404; unavailable remote sources return 503. Remote enabled state is checked on
every request, including cache hits. Private fields and arbitrary text are
rejected. Existing target-language titles, descriptions and system-tag names
take precedence over generation. Missing Traditional Chinese fields use the
matching authored Simplified field, or obtain its generated Simplified translation
through the shared queue and cache. OpenCC `s2t` converts that text locally before
protected names are restored; selecting either script never sends a Traditional
target to the model. Authored Traditional fields retain precedence. Native
Simplified text uses the same local conversion. A successful `native` response
whose text differs from its original displays the converted text by default and
allows viewing the original; same-language, unchanged native text has no
translation action.

Remote titles, tags and directory display names have no durable work or
catalogue-entry identity. Their successful model output is stored in
`source_field_translation`, keyed by source, work code, field, real relative
path, original text, target language, model, endpoint, reasoning switch and
template version. Repeating the same browse therefore reuses the row instead of
calling the model again. This table is display cache, not searchable corpus: it
has no FTS table or trigger and is never read by library or source search. The
source is still revalidated before a cached row is considered, so disabling or
restricting a source cannot be bypassed through this cache.

Responses contain `text`, `original`, `language`, `status` (`original`, `existing`,
`translated`, `native`, `failed`), optional error `code`, and optional `cacheStatus`.
`origin` resolves original text without calling the model. Circle and voice actor
names are replaced with placeholders before generation; missing, duplicated or
modified placeholders reject the output. Explicit colon-labelled credits such as
`CV:`, `声優:` and `サークル:` in public titles and descriptions supply the
same local protection list, including unregistered cards with no sidecar. A closed
`(CVName)` credit also qualifies without a colon, including full-width CV letters
and parentheses. Inline brackets and line/section separators bound these credits;
unlabelled prose does
not infer people or circles. A card's credits also protect its directory display
names and its series title. This protection does not create metadata or alter
media paths. Personal notes and personal tags have
no automatic translation path. Conversion failures return the verified original,
`status=failed` and `translation_conversion_failed`; the same original/retry
controls remain available. Conversion accepts at most 256 KiB of valid UTF-8 text.

Public name evidence is resolved consistently for interactive fields, series and
prefill. A linked catalog entry uses its work's credits; an unregistered entry
uses its explicit title and sidecar credits. A series includes its admitted
shared-source members and explicitly restored parent/episode works. Catalog
aliases resolve to the retained successor before field validation, protection
snapshots and cache identity are chosen. Series resolve member evidence in batches
of at most 200 ids, deduplicate registered parent and episode works, and read one
consistent database snapshot. Prefill shares an unregistered entry's decoded
evidence across languages; every generation and persistence guard still checks
the current published row before reusing that evidence.

A changed published protection set retires only the affected model translations
and their failure budgets. Native and unrelated rows remain valid. Source
publication retains the old public set during preparation and retires the old
models at its commit marker, including models for shared series on other
sources. Coverage, search and prefill exclude those retired rows before physical
cleanup; bounded cleanup preserves a replacement generated after the marker.
The field snapshot is checked before and after generation and inside the cache
or failure write transaction. An old protection set returns retryable
`translation_content_changed` and does not spend the current retry budget.
Prefill also rechecks source readability when a queued model call starts and when
native, model or failure rows are saved. Disabling a source or changing its type
prevents pending items from generating or recording a new failure budget.
Registering a series or restoring an unchanged parent relation does not
invalidate translations when its published names remain identical. Source
display-cache and shared-tag vocabulary keys also distinguish the field's
protected name set.

The pure Go dependency `github.com/longbridgeapp/opencc` is pinned to `v0.3.13`.
It embeds the upstream OpenCC dictionaries and requires no C runtime, dictionary
installation or outbound request. The `s2t` converter initializes once per process
on first use; subsequent conversions read the shared immutable dictionaries.
Only the Simplified model output enters the disk cache. Traditional text is
computed for each response, so a dictionary upgrade cannot reuse a stale
Traditional derivative or overwrite Simplified text. Frontend state keys retain
the selected display language. Cache budgets and model/template invalidation
apply to the shared Simplified entry.

`ContentLanguageProvider` reads the account's display preference independently
of UI locale. `ContentTranslationScope` supplies the resource and the optional page-wide original
view. Each translated field handles its original view and retries independently.
`ContentResourceScope` changes the resource for a source directory. `TranslatedText` accepts a public field, display text, optional
resource, media id and path. It renders plain text, translates visible dynamic
content, retains original text while waiting or after failure, and cancels stale
requests on language, resource, page or account changes. A field asks for a
translation when it comes within 400 px of the viewport and keeps that request
while it is scrolled away, so a translated card is not requested twice. The
latch is per request key: changing the display language or the resource drops
the field back to "not requested", so only what is on screen asks for the new
language instead of the whole page the reader has visited. A field that has not
asked shows its original text and no progress note. The content-language
event refreshes text without remounting the detail or changing the selected
directory, edition, media identity or player state.

The provider refreshes the authoritative configuration version on navigation,
settings saves, focus and visibility changes, and once a minute while visible.
Translation responses can request a version refresh but cannot replace the
authoritative version with an older one. Account identity, permissions and API
session generation scope pending requests; persistent rows also distinguish
the original text, language and configured model version.

All browser batch requests share two transport slots across render frames,
languages and title prefetch. Cancelled queued requests release their waiters;
settled or failed requests release their slots. Prefetch checks the same scoped
in-flight keys as visible fields.

The browser's IndexedDB display cache has a 100,000-entry and 50 MiB budget.
Its metadata ledger tracks byte counts and recency in the same transactions as
payload writes. Maintenance reads the ledger and oldest metadata index, with
at most 128 entries per transaction, yielding between batches. Existing v1 rows
are accounted through a resumable cursor before eviction. Concurrent callers
share one maintenance run, and writes during maintenance request another pass.
These rebuildable display rows are separate from the server's searchable corpus.

## Resource budgets and cache

| Setting | Default | Accepted range |
| --- | --- | --- |
| `concurrency` | 8 | 1–16 |
| `queueLimit` | 2048 | 0–4096 |
| `maxEntries` | 0 (unlimited) | 0–2,000,000 |
| `timeoutSeconds` | 60 | 1–60 |
| `cacheBytes` | 256 MiB | 4 KiB–4 GiB |
| `minFreeBytes` | 2 GiB | 0–1 TiB |

Interactive content requests and the background prefill pass run on separate
lanes of one scheduler. Interactive work is always chosen first; a queued
background job is promoted when a viewer asks for the same content. Identical
in-flight requests share one job, and cancelling the last reader cancels it. The
queue holds no database connection while waiting; at most 512 readers are
admitted. The timeout includes waiting. Trials require an immediately free lane
and otherwise return `translation_busy`.

The interactive lane holds 256 waiting items and the background lane follows
`queueLimit`. Total concurrency is `concurrency`. Outside 00:00–08:00
Asia/Shanghai the background lane is limited to two simultaneous calls, so a
viewer still finds a free worker; inside the window it may use every slot.

`content_translation` is durable search corpus, not an LRU cache. It stores one
row per `cache_key` with `origin` `native` or `model`; `origin=native` rows hold
the source text unchanged and never increment model usage. There is no
`last_used_at`. Current `field='title'` rows for `work`, `source_catalog_entry`
and `catalog_series`, plus `field='description'` rows for `work`, are required
for language-specific search and are never eviction candidates. `tag` and
`directory` rows remain display-only; `source_catalog_entry` has no description
column, so entry descriptions are not invented. `config_key` covers the model,
base URL, template version and reasoning switch; a model row with another key
is stale and is not part of current coverage. Only `tag`/`directory` model rows
and all `source_field_translation` rows are rebuildable display cache; they may
be evicted within the configured budgets. `source_field_translation` has no FTS
table and is never read by content search.

Two administrator budgets bound the rebuildable display cache in a maintenance
pass that runs beside the prefill worker: `maxEntries` limits the number of
evictable model rows (zero means unlimited), and `cacheBytes` bounds their
measured SQLite page footprint through `dbstat`, including indexes and FTS
shadow tables. The measurement constrains `dbstat` by the names of those
translation tables and indexes, so unrelated catalog and publication pages do
not contribute scan work. Budgets below 1 MiB fall back to UTF-8 text bytes because one
SQLite page is already larger than the configured value. Native rows carry
authored text and are never eviction candidates; personal records and source
identities are in other tables and are never touched. Superseded rows are
removed before live rows. The pass runs bounded batches so the SQLite writer is
never held for a whole trim. If the budget is exceeded only by persistent
title/description rows, the status reports `over_budget`; it does not delete search-critical
translations. When `minFreeBytes` is not met, new rows are not written at all:
the caller still returns the translation it already fetched, reports
`paused_low_disk`, and the durable copy waits for space.

Durable writes coalesce into one pending maintenance notification. The single
prefill worker attempts maintenance at startup and at most once per minute,
with a ten-second context budget and at most twenty batches of 500 rows per
cleanup phase. Each short transaction checks current corpus protection before
removing the oldest evictable rows. A source-only cache bypasses corpus
classification only when the same transaction confirms the content table is empty. A measured excess is consumed before the next
page measurement; while a page budget remains exceeded, at least one bounded
batch is removed because small deletions need not release a B-tree page.
A failed or incomplete pass resumes on a later tick; request completion does not
wait for retention. An unchanged durable revision skips the maintenance scan.
Application restart always rechecks maintenance.

A content change produces a new `cache_key` because the source text is part of
it. The previous row is stale and the periodic retention pass removes it as
superseded; it is never counted as current coverage. `zh-tw` viewers read the
`zh-Hans` row and convert it with OpenCC `s2t` at display time, so the corpus
does not store a second full-text copy. A title or description detected as
`zh-Hant` is written as a native row and participates in searches for both
scripts. The background prefill enumerates entry title, series title and local
work title/description. Its durable cursor carries kind, field, id and
language, in that order, so one entity receives every model language before the
scan moves on. It writes native rows for text already in the target language
before queueing model calls. A failed item is stored in
`translation_prefill_failure` with its source hash, attempt count and next retry
time; `NULL` next retry means no attempt is scheduled. The attempt budget
survives a restart. Changed source text starts a new hash, and changed published
names retire the affected budget under the protection rules above.
`complete` is written only when the effective corpus
has at least one item and no missing, stale, failed or retry item. A scan that
reaches its end with no continuable new item, no due retry and an exhausted
failure writes `failed`; that status is not terminal and the next due retry or
new item still resumes the same worker. A scan that revisits its prefix fills
untracked gaps and leaves tracked failures to the persisted retry schedule.
For `zh-tw`, display coverage counts native `zh-Hant` first and current
`zh-Hans` as derived coverage for the remaining fields. Each field contributes
at most once. Completion depends on the four generation languages. The runtime
language summary counts stored rows.

`translation_corpus_revision` advances in the same transaction as semantic
changes to entities, source enablement/type, published generations, admission,
series membership, translations, failures and translation settings. A separate
cache revision tracks source display-cache writes without restarting completed
prefill. Timestamp, playback and unrelated metadata writes do not invalidate
coverage. One SQL snapshot materializes the effective corpus once for every
language; completion records its checked revision only if no concurrent entity
or configuration change invalidated the scanned prefix. The persisted checked
revision makes unchanged complete ticks constant-cost across restarts. Operator
snapshots are reused only for the matching revision and configuration; changing
the corpus during an observation returns an error and a later poll retries.
Series membership and admission use shared sets within each query, including
while a catalog publication retains before-images. The operator budget classifies
each translation row once and reuses those totals for cache counts, persistent
text and page attribution.

Display-language search applies only to text clauses and covers `title` for
entries and series, plus `title` and `description` for works; `tag` and
`directory` translations are not search inputs. The language mapping, the
`origin` boundary and the short-query scan order are in
[the data model](../architecture/data-model.md#translation-corpus).
`idx_content_translation_short_scan` is
`(language, entity_kind, field, source_id, browsable, id, origin, config_key,
translated_text, entity_id)`.

`source_id` and `browsable` are stored conclusions about a row. `source_id` names
the source an entry or series belongs to. `browsable` means the stored source
text still equals the entity's current text, the owning source is enabled, and
the card passes the admission bounds. Both sit in the index prefix, so a
short per-source search answers language, kind, field, source, admission and text
from one index range. `entity_id` is the last column so the returned ID also comes
from the index. For terms of three or more characters, the remote source query
selects trigram hits first, then reads the matching published entries and their
series memberships. The card page and its exact total use that same result set,
including when the requested page has no cards.

`content_translation_scope` is the single definition of that conclusion.
Triggers recompute the affected rows when an entity title, source, admission
generation, series membership, or source enabled flag changes. A file write
clears `browsable` and the publish transaction restores it, which makes a missed
refresh hide a card rather than show one that cannot play. `catalog_entry_searchable`
holds the shared card rule both the entry and series arms read.

The short-query card budget, the scan order and the `truncated` rule are
stated once in
[the data model](../architecture/data-model.md#translation-corpus).

`translationPersistentCorpusSQL` excludes current corpus rows from eviction.
The `maxEntries` and `cacheBytes` limits are soft: when current title or
description rows alone exceed them, the coverage status reports `over_budget`
and keeps those rows. Only `tag`/`directory` model rows and
`source_field_translation` rows are eviction candidates.

A 1-2 character query stays inside the 100 ms budget, including a needle that
matches nothing. Counting the complete match set without a budget is diagnostic
only and never serves a request path.

Free space is read from the nearest existing parent before the data directory
exists. Low space pauses new background generation (`paused_low_disk`) while
keeping stored rows readable; raising free space permits later generation. The
prefill worker checks `minFreeBytes` plus a write headroom before starting a
batch, records `paused_low_disk` in `translation_prefill_state.last_error`, and
resumes on its own once the floor is met again; an operator-requested `paused`
status has an empty `last_error` and stays paused. An interactive request keeps
its model result rather than discarding a paid call, but the corpus row is not
written while the volume is below the floor. The response reports
`paused_low_disk`; the prefill pass records the item as a pending failure so a
later pass retries it. Failed and empty generations are never stored. Stored
rows report `hit`, freshly generated rows `stored`.

A field that has asked for its translation and has no answer yet shows the
original text with a progress note; a field outside the viewport shows only the
original text, because no request exists to report. The note is bounded: after `CONTENT_TRANSLATION_PENDING_TIMEOUT_MS` the
field reports that the translation has not finished and offers a retry, instead
of presenting an unanswered request as ongoing work. The wording does not claim
the request is queued: at that point it may still be generating. A settled
answer — success or a classified failure — replaces the note even when the
bound has passed.

## Model contract and limits

The default model invocation name is `Index-Translate-35B-A3B`; a configured name
is sent without replacement. The base URL is unset until an administrator saves
the service URL. The caller appends `/chat/completions` to that base.

Template `index-user-v2` versions the prompt and the local explicit-credit
protection protocol. A version change invalidates model output in persistent
corpus, source-field display caches and browser caches through the configuration
key and public version endpoint. Native rows stay valid. Stale model rows are
excluded from target-language search and current coverage while the existing
bounded prefill pass regenerates them; original-language reads remain available.
No concurrency, timeout, retry or disk budget changes accompany invalidation.

The template uses one user message with automatic source language:

```text
请将以下文本翻译为{target-language}，直接输出翻译结果，不要进行任何解释。

{source-text}
```

The language names are 简体中文, 英语, 日语 and 韩语. This is the unconstrained
single-user template from the [Index model card](https://huggingface.co/IndexTeam/Index-Translate-35B-A3B-preview)
and [official client](https://github.com/bilibili/Index-Translate/blob/main/inference/llm/call_api.py).
Requests set `temperature=0`, `stream=false`, and a token budget derived from the
input length: 256 for short text, up to 4096. The default
`disableThinking=true` sends `chat_template_kwargs.enable_thinking=false`.
Administrators may disable that extension for compatible services that reject it;
there is no automatic parameter downgrade or repeated generation.

Input is at most 8 KiB, HTTP
request JSON at most 64 KiB, and buffered response data at most 256 KiB. The
whole completion timeout defaults to 60 seconds and is adjustable from 1 to 60.
Request cancellation and application shutdown cancel the upstream request.

The shared outbound policy restricts requests to the administrator's exact
configured origin, including an intentional private or reserved address. Unusable
addresses remain rejected. DNS is resolved and validated once per connection,
then the transport dials that numeric address. All redirects are refused. TLS
certificate verification remains enabled. The transport follows the Other
proxy scope. Trial, interactive and background calls share a single bounded
connection pool for the configured base URL, resolved proxy route and timeout.
Endpoint, route or timeout changes replace that pool and close its idle
connections. A completion failure does not replay the generation.

Only one string completion with `finish_reason=stop`, nonempty content and no
thinking blocks is accepted. Errors distinguish empty output, output-limit
truncation, invalid or unfinished responses, authentication, rate limits,
rejected parameters, redirects, destination policy, size limits, timeouts,
cancellation and generic upstream failures. Public errors contain fixed codes
and messages, never upstream bodies, credentials, private endpoints or transport
error details. Upstream 401 becomes HTTP 422 so it does not invalidate the user's
Kikoto session. Trial failures never include successful translation text; public
content failures retain the verified original text.

## Verification

HTTP and restart tests use production routes, real sessions and migrated SQLite:

The numbered chain ends at the current migration head, and the matching
`compat/<head>_dev.sql` development baseline is packaged. Local Go tests and
`cmd/translation-bench` use `internal/migrationfixture`, which copies the
packaged catalog and injects no-op placeholders only when a version is absent
from the packaged chain. Those files are test fixtures only and are not
committed. Regenerate a development compat baseline with
`cd backend && go run ./cmd/schema-baseline -migrations . -version-file ../../VERSION`;
do not hand-write a `compat/NNN_dev.sql` while the chain has a gap.

`cmd/translation-bench` uses the bounded high-cardinality synthetic work-code
constructor and refuses more than 400,000 entities. A query failure has an
explicit `error` in the JSON result, preserves its successful sample count and
plan, and omits latency percentiles. Other query results remain in the report;
the command writes that report and exits nonzero if any query failed. A failed
query is never printed as a successful zero-latency summary.

```sh
cd backend
go test ./internal/httpapi -run '^Test(ContentTranslation|SourceFieldTranslation|Translation(AdminConfiguration|Configuration|Trial|Retention))' -count=1 -v
```

The opt-in Playwright test starts a disposable real backend process and an
external model stub. Build with `make backend-build`, install the existing
Playwright browser with `make frontend-playwright-install PLAYWRIGHT_INSTALL_ARGS=chromium`,
and run a Vite instance on a dedicated port with `VITE_API_BASE_URL` pointing at
the test backend (default `http://127.0.0.1:17611`). Set `PLAYWRIGHT_BASE_URL` to
that Vite instance and `KIKOTO_E2E_BACKEND` to the absolute built binary path;
`KIKOTO_E2E_API_URL` can override the backend address. Select
`translation-settings.spec.ts --project=desktop-chromium --workers=1` through
`make frontend-e2e E2E_ARGS='...'`. On Windows, install dependencies before
starting Vite and use Make's `-o frontend-install -o frontend-playwright-install`
for the test invocation to avoid replacing a loaded native dependency. The test
copies a Windows executable into its private temporary directory, shuts down
the owned process and model stub, then removes that directory. Screenshots,
traces and video are disabled; assertions cover controls, text and real API state.

For the content workflow, run `go run ./tests/content-translation-fixture` from
`backend`, then Vite with `VITE_API_BASE_URL=http://127.0.0.1:17612` on port 3112.
Run `make -o frontend-playwright-install frontend-e2e
E2E_ARGS='content-translation.spec.ts --project=desktop-chromium --workers=1'`
with `PLAYWRIGHT_BASE_URL=http://127.0.0.1:3112` and
`KIKOTO_CONTENT_TRANSLATION_URL=http://127.0.0.1:17612`. The fixture uses production
routes, real sessions and migrated disposable SQLite, replacing only the external
model. `POST /__fixture/stop` closes it and removes its owned temporary directory.
The three tests disable screenshots, traces and video, and verify text,
preferences, cancellation, pagination, original/retry controls and dynamic files.
`traditional-translation.spec.ts` uses the same fixture for two additional
nonvisual script-switching, name-preservation and failure/retry scenarios. Override
`CONTENT_TRANSLATION_FIXTURE_ADDR`, `PLAYWRIGHT_BASE_URL` and
`KIKOTO_CONTENT_TRANSLATION_URL` together when choosing dedicated test ports.

`TestTranslationLiveConfiguredService` is skipped by normal tests. For a finite
dedicated HTTPS sample, inject `KIKOTO_TRANSLATION_LIVE_CONFIG` as process-only
JSON containing `baseUrl`, `apiKey` and `model`. Do not put those values in
arguments, source, logs or tracked files. The test saves them through the real
API into a disposable private test database and issues one short Japanese to
Simplified Chinese request; cleanup closes and removes the test database.
`TestContentTranslationTraditionalLiveConfiguredService` uses the same opt-in
configuration for two neutral Japanese/Chinese public titles. It requests
Traditional, Simplified and Traditional again through authenticated content routes,
checks one stored generation and two cache hits per title, and logs only the
synthetic text, configured model and timing. It is skipped in ordinary tests.
