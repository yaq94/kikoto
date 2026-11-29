# Unreleased

> [!IMPORTANT]
> This release rebuilds the source catalog identity tables. Take a database
> snapshot before upgrading and keep the previous image available for rollback.

This release adds translation of catalog content, a recoverable full source
index, multi-source directories, and personal records for numberless works and
series.

<details>
<summary><strong>Content translation</strong></summary>

- Administrators configure one translation endpoint, model, and key; the key
  stays server-side and is returned masked.
- Titles, descriptions, system tags, and directory names follow the display
  language, with the original text always available.
- Traditional Chinese conversion reuses the Simplified translation and keeps
  circle and cast names verbatim. Explicit CV and circle credits inside public
  prose are protected even without sidecar or registered-work metadata.
- The `index-user-v2` protection protocol invalidates earlier model translations
  in display caches and searchable coverage. Native text remains available; the
  existing bounded prefill rebuilds model rows. Plan for up to four model-language
  slots per corpus field, minus native slots, with at most three persistent
  attempts per missing slot. Original-language reads remain available during
  rebuilding; target-language search includes only current translations.
- Translations are cached per source text, model, and template, with bounded
  concurrency, queueing, and storage.
- Published credit changes retire affected model translations and retry budgets,
  including shared-source series, restored episodes, metadata updates and
  retained catalog aliases. Native and unrelated translations remain available.
  Old in-flight responses cannot replace the current protection set; publication
  cleanup preserves newly generated replacements.
- Large series read protected credit evidence in bounded batches without repeating
  parent and episode work reads. Prefill shares unchanged sidecar evidence across
  languages and rechecks source readability before queued calls and writes.
- Startup isolates malformed persisted credit evidence per work, keeps its prior
  projection and retry state, and continues processing valid works.
- Mini cards keep original-text and retry controls beside the title, with
  separate touch targets and keyboard focus recovery when native text arrives.
- A manual background translation pause survives disk checks and completion of
  an in-flight batch. Resuming fills missing fields without bypassing retry delays.

</details>

<details>
<summary><strong>Source catalog</strong></summary>

- Anonymous OpenList sources expose numbered and numberless audio as catalog
  cards with directories and playback, without downloading media.
- A recoverable full index walks every directory page by page, stores durable
  checkpoints, and reports per-partition progress, failures, and unconfirmed
  empty directories.
- Daily updates reuse an unfinished scan instead of starting a second
  full-tree job; low disk space pauses the scan without losing progress.
- Renames, missing directories, deleted sources, and restored directories keep
  the card and its personal records.
- A failed source-root request preserves the published catalog. Publication
  resumes media and translation preparation in bounded batches.
- Localized long-word searches use matching index rows before loading card
  details, including empty pages and their result counts.

</details>

<details>
<summary><strong>Works and personal records</strong></summary>

- One work shows every source directory and switches between them without
  interrupting the current track.
- Numbered works, numberless works, series, and episodes each keep private
  ratings and notes; a shared identity reuses the current user's record across
  sources.
- Shared association and split show a preview, require each affected user's own
  conflict decision, and keep both playback editions.
- Personal data export and import cover every record type and remain compatible
  with the numbered format.
- Source cards reload the current user's favorites and listening state, and
  prevent duplicate queue requests when returning to an in-flight source page.
- Reviews saved during a source switch update the matching work without
  discarding an unfinished draft; failed identity checks provide a retry.
- Mobile information and directory panels preserve drafts and expose the
  selected panel to keyboard and assistive-technology users.

</details>

<details>
<summary><strong>Reliability</strong></summary>

- The source index bounds each request, response size, batch, and write
  transaction, and releases the database between batches.
- Unknown and stale catalog directories are checked in the background while
  known directories stay readable.
- Browser tests cover the mobile directory skeleton, favorites navigation, and
  cover touch behavior without layout gates.

</details>
