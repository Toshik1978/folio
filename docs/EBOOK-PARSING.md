# Ebook Parsing

> How folio reads metadata and covers from book files, plus the annotation
> rendering pipeline.
>
> **Status:** Implemented. The files are read by the
> [`github.com/Toshik1978/ebook`](https://pkg.go.dev/github.com/Toshik1978/ebook)
> library; `internal/ebook` is folio's thin adapter over it.

---

## Overview

The library reads one book file and returns either its bibliographic metadata or
its cover image. It picks the reader by extension (`.epub`, `.fb2`, `.fb2.zip`,
`.mobi`, `.azw`, `.azw3`, `.pdf`), and it also lists Calibre libraries (package
`ebook/calibre`, used only by `internal/ingest/calibre.go`). How each format is
parsed, its limits and its quirks are documented there, in the README and the
package docs. **A parsing bug is fixed in the library**, not here.

`internal/ebook` re-exports the parts folio uses under folio's names and adds
what the library leaves to its callers:

- `ebook.Metadata` (title, authors, series + series number, language,
  annotation, publisher, year, genres, identifiers, page count), which online
  providers can also add a cover to;
- the preference ranks of the formats and whether a format is read for
  descriptions;
- the reasons stored for unreadable books;
- debug logging and crash reports.

It is the only package on the reading path that names formats: callers build one
dispatcher and never name a format. The library is pure Go, so the binary still
builds statically (`CGO_ENABLED=0`) for Alpine/Distroless. See
[BUILD-AND-DEPLOY.md](./BUILD-AND-DEPLOY.md).

---

## Public API

### Building the dispatcher

`ebook.NewStandardDispatcher()` returns a `*Dispatcher` over the library's
readers. The composition root (`cmd/folio-idx`) builds one and injects it; tests
use it too.

It accepts options. `WithCrashReporter(r)` installs an optional `CrashReporter`
(`ReportCrash(place, detail string, recovered any, stack []byte) bool`, true when
the crash was queued as a message). When a reader panics, the library recovers it
into a `*PanicError`, and the dispatcher reports it with place
`book-file reading` and a detail such as `epub parser, metadata read`. The
reporter receives no file name (that is catalog content); the book itself is
listed once in the run's unreadable summary as `crashed`.

The exported surface is **format-agnostic**: no exported identifier (type,
function, constant, variable, or method of an exported type) has a camelCase
word equal to a format label or extension (`epub`, `fb2`, `fbz`, `mobi`, `azw`,
`azw3`, `pdf`).
`ebookSuite.TestPublicSurfaceFormatAgnostic` parses the package and enforces
this; `ingestSuite.TestNoFormatNames` keeps format names out of `ingest` and
`covers` from the consumer side.

The dispatcher also answers the format questions callers need without naming a
format:

| Method | Answers |
| :--- | :--- |
| `Supported(name)` | whether the extension of `name` is read |
| `Format(name)` | the stored label (`book.fb2.zip` → `fb2`; `""` if unsupported) |
| `Rank(format)` | preference among a book's files, by stored label (see [Traits](#traits)) |
| `Describes(format)` | whether files of that label are read for descriptions |
| `Extensions()` | every extension that is read, sorted (used by guard tests) |

`ContentType(format)` maps a stored format label to its MIME type
(`application/octet-stream` when unknown); `bookfile.ContentType` delegates to
it.

### Source

Every read works on an `ebook.Source` — `{Name, R io.ReaderAt, Size}` — never a
path. `Name` is the file name (or archive entry name) and is what the
dispatcher routes on. Two constructors exist:

- `OpenFile(path)` opens a plain file read-only and returns the `Source` and an
  `io.Closer`. `R` is `TagIO` over the `*os.File`, so every read error other
  than `io.EOF` matches `ErrSourceIO` (retryable). Open/stat errors keep their
  cause (e.g. `fs.ErrNotExist`) and do not match it.
- `OpenZipEntry(f *zip.File, limit)` exposes a zip entry that inflates lazily:
  it inflates sequentially only up to the furthest offset read and keeps the
  inflated prefix in memory. Holding more than `limit` bytes returns
  `ErrTooLarge`. Production passes `MaxEntryBytes` (64 MiB); tests pass a small
  limit. The returned `io.Closer` releases the decompressor and the buffer.

`TagIO(r)` wraps any other `io.ReaderAt` (for example the `*os.File` under a
`zip.NewReader`) so its read errors match `ErrSourceIO` too.

### Metadata and Cover

The dispatcher has two operations, each taking a context, a logger and a
`Source`:

- `Metadata(ctx, log, src)` reads the bibliographic metadata. It never sets
  `Metadata.Cover`. That field stays because online providers (`metasearch`,
  `api/enrich.go`, `api/match.go`) fill it.
- `Cover(ctx, log, src)` returns the cover image bytes, or `(nil, nil)` when the
  file has no cover. Bytes that are not a decodable image are returned as-is; the
  `covers` package marks them none (`cover_state = 2`). A cover over 10 MiB is an
  `ErrTooLarge` error.

An error carries the file name and matches one of the kinds below. Match kinds
with `errors.Is`, never the text.

### Traits

`formatTraits` (`internal/ebook/dispatch.go`) gives each format a rank and says
whether it is read for descriptions:

| Format | Rank | Describes |
| :--- | :---: | :---: |
| EPUB | 4 | yes |
| FB2 (`.fb2`, `.fb2.zip`) | 3 | yes |
| MOBI family (`.mobi`, `.azw`, `.azw3`) | 2 | yes |
| PDF | 1 | no |

Rank orders the files of one book (higher is preferred); `Describes = false`
means the format is never read for descriptions. Both are looked up by the
**stored** label; an unknown one gives `0` / `false`. A library release that reads
a new format needs an entry here (`dispatchSuite.TestEveryReadFormatHasTraits`).
Ingest injects `Rank` instead of keeping its own format priority table.

### Errors and broken reasons

| Error | Meaning | `ReasonOf` |
| :--- | :--- | :--- |
| `ErrSourceIO` | the book's bytes could not be read | retryable (`ok = false`) |
| `ErrTooLarge` | an entry exceeds its size cap | `too_large` |
| `ErrMalformed` | content that could not be parsed | `corrupt` |
| `*PanicError` | a reader panicked (value in `Value`) | `crashed` |
| context errors, open errors | cancelled / unknown | retryable (`ok = false`) |

`ReasonOf(err)` maps an error to its broken `Reason`. `ErrSourceIO` wins when an
error also matches a broken kind. `ReasonMissingEntry` (`missing_entry`) is
declared here but raised by ingest's resolver, when an archive has no entry for
a book file.

### Reader version

`ReaderVersion` is the library's constant that identifies its reading logic.
Broken-read records carry the version that produced them, and a record is trusted (the file is not read again) only while its version and the file's
fingerprint still match: ingest's `readBook` gate compares the stored
`book_read_failures` row against `ReaderVersion` and the recomputed fingerprint
before opening any file (see
[DATABASE.md](./DATABASE.md#read-failures)).
The library raises it when a release could read a file that failed before, so
updating the dependency makes folio retry the books recorded as broken.

### Metadata model

`ebook.Metadata` carries a `SeriesNumber float64` (0 = unknown) alongside the
`Series` name, so the series **index** survives parsing — not just the name.
`recordFromMeta` threads it into `bookRecord.SeriesNumber`, and the ingest
gap-fill stores it on the logical book (see
[DATABASE.md](./DATABASE.md#metadata-merge--gap-fill)).

---

## Format notes that matter to folio

The parsing details are the library's. These are the points folio's own behaviour
depends on:

- **Year** — `ParseYear` accepts the first 4-digit number of a date only when it
  is at least 1000, which rejects sentinel dates such as `"0101-01-01"`. The
  Calibre importer applies the same floor.
- **EPUB** — descriptions are already HTML and need only the serve-time
  sanitizer. Every `<dc:subject>` is a genre candidate; free text that is no
  canonical label is discarded (see [Genre taxonomy](#genre-taxonomy)).
- **FB2** — `.fb2.zip` normalizes to the `fb2` format label, so the stored
  `book_files.file_format` and the served Content-Type match a bare FB2. Metadata
  needs only the header, so over a lazy zip entry only its first part is
  inflated. Genres are flibusta codes, mapped by the genre taxonomy. The FB2
  annotation markup is rewritten to the HTML subset the sanitizer keeps. Of
  several `<sequence>` elements, the first that has a number gives the series.
- **MOBI / AZW3** — a description exists only when the file has EXTH record 103,
  which retail KindleGen files often lack. That is a **data-availability** gap;
  the remedy is a sibling format that supplies the description through ingest
  gap-fill (see [DATABASE.md](./DATABASE.md#metadata-merge--gap-fill)).
- **PDF** — the cover is the first usable embedded image of page 1; no page is
  rendered, so it can be a decoration, and a born-digital PDF without one gets
  the placeholder. Descriptions are plain text.

---

## Metadata coverage by format

What each format can populate (✓ = yes, — = not available in the format):

| Field | EPUB | FB2 | MOBI / AZW3 | PDF |
| :--- | :---: | :---: | :---: | :---: |
| Title | ✓ | ✓ | ✓ (EXTH 503 ▸ header) | ✓ |
| Authors | ✓ | ✓ | ✓ | ✓ |
| Genres | ✓ (`dc:subject`, free text) | ✓ (`<genre>`, flibusta codes) | — | — |
| Annotation | ✓ (HTML) | ✓ (normalized) | ✓ (EXTH 103, often absent) | ✓ (info `Subject`, plain text) |
| Series | ✓ | ✓ | — | — |
| Series number | ✓ (`calibre:series_index`) | ✓ (`<sequence number>`) | — | — |
| Language | ✓ | ✓ | ✓ (EXTH 524) | — |
| Publisher | ✓ (`dc:publisher`) | ✓ (`publish-info`) | ✓ (EXTH 101) | — |
| Year | ✓ (`dc:date`) | ✓ (`publish-info`) | ✓ (EXTH 106) | ✓ (`CreationDate`) |
| Pages | — | — | — | ✓ |
| Identifiers | ✓ (`dc:identifier`) | ✓ (ISBN) | ✓ (EXTH 104 ISBN) | — |
| Cover | ✓ (manifest) | ✓ (base64) | ✓ (EXTH 201 + `firstImageIndex`) | ✓ (page-1 image) |

The Calibre and INPX importers don't parse files directly — they read the index
(Calibre `metadata.db`, INPX records), which carries title/authors/series/etc.
Fields missing from an edition stay NULL and may be gap-filled from a sibling
format (see [DATABASE.md](./DATABASE.md#metadata-merge--gap-fill)).

Two further tiers fill what the index and sibling formats can't, lazily on first
view: a **local backfill** parses the actual book file
(`ingest.LocalBackfiller` over `ingest.Extractor.Description`; it matters most
for INPX books, recovering the annotation and identifiers the index lacks, and
the **Deep Index** runs the same read in bulk), and an **online enrichment** tier queries
Google Books for the metadata-poor formats above — PDFs (no
annotation/genres/identifiers) and retail MOBIs (often no EXTH 103 description)
especially, matching by ISBN or title+author. Both gap-fill, are guarded, and run
at most once; see [DATABASE.md](./DATABASE.md#lazy-metadata-tiers-on-view).

---

## Genre taxonomy

Raw genre strings from every source are folded into a small, curated set of
canonical labels by `normalizeGenres` (`internal/ingest/genres.go`) before they
are linked to a book — on both the insert and the overwrite merge path. The
taxonomy has two parts:

- **`fb2GenreMap`** — maps raw flibusta/INPX codes (`sf_history`,
  `prose_classic`, …) to a canonical label (`Alternative History`, `Classics`).
  It holds the FB2 genre taxonomy (FictionBook XSD codes mapped to canonical
  BISAC genres), is the source vocabulary every library's genres are mapped
  through (including the genre filters), and lives in `internal/ingest` because
  it serves all sources and filtering, not format reading.
- **`targetGenres`** — the whitelist of canonical labels. A raw string that is
  already a canonical label (case-insensitive) passes through unchanged.

**The canonical labels are BISAC subject labels** (`Science Fiction`, `Crime`,
`Mystery & Detective`, `Biography & Autobiography`, …). That single choice is
what makes the three sources converge:

- **Google Books** returns BISAC-derived category *paths* (`"Fiction / Science
  Fiction / Space Opera"`). `normalizeRawTag` matches the whole string first,
  then — failing that — splits on `/` and matches each segment, so a path still
  contributes its recognized segment(s) (here, `Science Fiction`). Aligning the
  whitelist to BISAC means enrichment fills the same shelves verbatim instead of
  dropping unmatched labels.
- **Calibre** tags survive by design when the library is itself BISAC-tagged,
  because each tag *is* a canonical label — Calibre tags run through the same
  `normalizeGenres` on import, so a non-BISAC tag would be silently dropped.
- **FB2 / INPX** codes are mapped to their BISAC label by `fb2GenreMap`.

Two intentional **non-BISAC** buckets are kept: `Nonfiction` (the catch-all;
BISAC has no such subject) and `Contemporary Fiction` (BISAC only has
"Contemporary" nested under specific genres). Neither is produced by Google
enrichment — they are FB2/manual-only — but both are heavily used shelves.

A string that matches **neither** map is **discarded by design** — the taxonomy
is deliberately curated rather than open-vocabulary.

The overwrite merge path re-links genres from the highest-priority edition, so a
book's stored genres are always the normalized set of its current metadata owner.
`relinkGenres` no-ops rather than wiping when nothing maps, so a higher-priority
edition without recognized genres can't erase the existing set. To recognise more
inputs, extend `fb2GenreMap` (new code→label) or `targetGenres` (new canonical
label — keep it a valid BISAC subject so Google enrichment can match it).

---

## Identifier normalization & links

Raw identifiers from every source (file parsers, Calibre, INPX, online
enrichment) are cleaned and deduped by `cleanIdentifier` / `cleanIdentifiers`
(`internal/ingest/identifier.go`) before they reach `book_identifiers`. Like the
genre taxonomy, this is a single-sourced cleaning pass — sync ingestion, the lazy
backfill, and Google Books enrichment all route through it
(`cleanedEbookIdentifiers`), so an identifier lands identically regardless of
which path produced it.

The rules:

- **Filter junk schemes** — drop the type entirely for `uuid`, `urn`, `uri`,
  `calibre`, `mobi-uid`, `local`.
- **Filter UUID-like values** — drop `urn:uuid:` / `urn:calibre:` prefixed values
  and anything that parses as a UUID (with or without a `uuid:` prefix).
- **Fold types to a canonical key** — `amazon-asin` / `mobi-asin` / `asin` →
  `amazon`; `isbn-10` / `isbn-13` / `isbn10` / `isbn13` / `isbn_10` / `isbn_13` →
  `isbn` (the `_10` / `_13` forms are Google Books' `IndustryIdentifiers` type
  strings). Folding to a shared key lets the `UNIQUE(book_id, type)` upsert
  collapse duplicates to one row.
- **Normalize values** — ISBNs lose any `urn:isbn:` / `isbn:` prefix, hyphens, and
  spaces and are upper-cased; ASINs are upper-cased.
- **Dedupe per type** — when several values fold to the same type, keep the best
  one: ISBN-13 beats ISBN-10 beats other lengths (`lookupISBN`); for other types
  the longer (more informative) value wins.

Because the persisted identifiers are the cleaned set, they also feed
`content_hash` — junk-only source edits (a dropped calibre UUID, ISBN
punctuation) don't change the fingerprint and so don't trigger a spurious
metadata refresh (see [DATABASE.md](./DATABASE.md#metadata-merge--gap-fill)).

### Provider links

At the serve boundary, `identifierURL` (`internal/api/bookview.go`) maps a cleaned
identifier type to an outgoing link the SPA renders on the book detail (a type
with no mapping renders as plain text, no link):

| Type | Link |
| :--- | :--- |
| `isbn` | `https://isbnsearch.org/isbn/{value}` |
| `amazon` | `https://www.amazon.com/dp/{value}` |
| `goodreads` | `https://www.goodreads.com/book/show/{value}` |
| `google` | `https://books.google.com/books?id={value}` |

The Google Books `google` type is supplied by online enrichment / Fix Match (the
volume id), so an enriched book always gets at least one canonical link.

---

## Annotation rendering pipeline

Annotations are rendered in the SPA via `v-html`
(`web/src/components/BookDetail.vue`, the book-detail modal body), so they must
be **sanitized** to prevent XSS. Sanitizing happens at the **serve boundary**
(not at ingest), plus a defense-in-depth pass in the client — three layers in
total:

- `toBookView` (`internal/api/bookview.go`) runs every annotation through
  `bluemonday.UGCPolicy()` before it leaves the REST API.
- The OPDS catalog sanitizes the same way: `bookEntry`
  (`internal/opds/feeds.go`) runs the annotation through its own
  `bluemonday.UGCPolicy()` before placing it in `<content type="html">`, so the
  HTML reaching reader apps is sanitized too.
- The SPA re-sanitizes client-side: `BookDetail.vue` runs the annotation
  through **DOMPurify** (`DOMPurify.sanitize`) before binding it to `v-html`.
  This is deliberate defense-in-depth — the browser never trusts the payload
  even if a server-side pass is bypassed or regresses. Covered by
  `BookDetail.spec.ts`.
- The MCP endpoint (`internal/mcpserver`) never returns HTML: its tools reduce
  the annotation to plain text with `htmltext.StripMarkup` (shortened to an
  excerpt in search results).
- Serve-time was chosen over ingest-time because it protects **every** source
  and any already-stored data immediately, with no re-ingest needed.

Sources differ in what they store, so each is shaped to land inside the policy's
allowed HTML subset:

| Source | Annotation form | Handling |
| :--- | :--- | :--- |
| EPUB / Calibre / MOBI | already HTML | sanitize only |
| FB2 | FB2 markup vocabulary | rewritten to HTML by the library → sanitize |
| PDF | plain text | sanitize only |
| Google Books (enrichment) | HTML/plain description | sanitize only (serve-time pass covers it) |

---

## Tests

The library tests the parsing; folio does not repeat that. `internal/ebook` tests
only what folio adds, in the usual testify-suite layout (see
[BACKEND.md](./BACKEND.md#test-strategy)):

- `dispatchSuite` — one real read that proves the wiring, the exact ranks, the
  field-by-field metadata copy, crash reports, and that every format the library
  reads has traits.
- `errorsSuite` — which errors mark a book as broken and which are retried.
- `ebookSuite` — the public-surface guard.

`ingest` covers the rest end to end: what a broken, oversized or temporarily
unreadable file does to the stored records and the served cover. Its extractor
tests use the committed `internal/ebook/testdata/` files (generated by `gen.go`).
`ingestSuite.TestNoFormatNames` also rejects a direct import of the library there.
