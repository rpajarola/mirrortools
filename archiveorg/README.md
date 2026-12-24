# archiveorg

Mirrors an [Internet Archive](https://archive.org) item to a local directory
by reading the item's metadata file listing and downloading each file over
plain HTTPS. Registers itself as the `archiveorg` method of the [`mirror`
CLI](../README.md).

No archive.org account or API key is needed, and there's no dependency on
the official Python [`internetarchive`](https://github.com/jjjake/internetarchive)
library — this is a from-scratch port of a script that used it, talking to
archive.org's public `metadata` and `download` endpoints directly instead.

## Usage

```
mirror archiveorg [-f] [-wait <duration>] [-retries <n>] <archive.org item> <destdir>
```

`<archive.org item>` can be a full URL — `https://archive.org/details/<id>`
or `https://archive.org/download/<id>` — or a bare identifier.

| Flag | Default | Meaning |
|---|---|---|
| `-f` | `false` | Re-download even if a previous run's `.done` marker is present in `<destdir>/<id>`. |
| `-wait` | `0` | Delay between requests, e.g. `1s` or `500ms`. |
| `-retries` | `5` | How many times to retry a request that failed with 429 Too Many Requests, a 5xx status, a network error or a bad checksum. |

Each item is mirrored into its own `<destdir>/<id>` subdirectory (created if
needed), so one `<destdir>` can hold several mirrored items side by side.
Every file listed in the item's metadata is downloaded there (subdirectory
structure in a file's own name, if any, is preserved). Once every file has
been fetched — or already matched what's on disk — and, wherever the
metadata supplied one, its md5 checksum verified, a `<destdir>/<id>/.done`
marker is written. A later run of the same item sees that marker and skips
immediately, unless `-f` is passed.

Unlike the Python `internetarchive` library, `.done` here is never written
for a partial or failed download: any error partway through is returned
immediately, no marker is written, and a subsequent run resumes rather than
silently reporting success. Files already on disk at their expected size are
skipped without re-fetching.

After all files are in place, each file's modification time is set to the
`<mtime>` its entry in the item's `<id>_files.xml` declares — when it was
last modified on archive.org, not when it was downloaded. This also applies
to files already on disk, so re-running with `-f` fixes up the mtimes of an
item mirrored before this was supported. Entries without an `<mtime>` are
left alone.

One file is exempt from checksum verification: an item's own
`<id>_files.xml` lists every file's checksum including its own `<file>`
entry, whose md5 was necessarily computed before that self-referential entry
existed — so it can never truthfully match its own declared checksum. This
is an archive.org quirk confirmed against multiple real items' metadata, not
a sign of a bad download.

## Rate limiting

Files are downloaded one at a time. A request that archive.org answers with
429 or a 5xx status, or that fails on the network, is tried again after
2s, 4s, 8s, ... (at most 10 minutes), or after as long as the response's
`Retry-After` header says. Other errors, such as 404, fail the run straight
away. `-wait` adds a fixed pause between all requests, for long runs that
should go easy on archive.org; it can be set once in the config file:

```toml
[archiveorg]
wait = "1s"
```

Requests carry a `mirrortools/<version>` User-Agent, so archive.org can
tell who is making them.

# wayback

Mirrors what the [Wayback Machine](https://web.archive.org) archived of a
URL, or of everything under a URL prefix, into one plain directory tree,
as if it had been mirrored from the live site. Registers itself as the
`wayback` method of the [`mirror` CLI](../README.md), which picks it for
any `https://web.archive.org/web/...` URL.

## Usage

```
mirror wayback [-wait <duration>] [-retries <n>] [-retry-failed] <Wayback Machine URL> <destdir>
```

The source is a URL as the Wayback Machine itself spells it:

| Source | Captures mirrored |
|---|---|
| `https://web.archive.org/web/*/https://www.sparc.com/standards/*` | every URL under `/standards/`, all captures |
| `https://web.archive.org/web/*/https://www.sparc.com/standards/v8.pdf` | that one URL, all captures |
| `https://web.archive.org/web/2003*/https://www.sparc.com/*` | the whole site, captures from 2003 |
| `https://web.archive.org/web/2003-2005/https://www.sparc.com/*` | the whole site, captures from 2003 through 2005 |
| `https://web.archive.org/web/*/*.sparc.com` | every host under `sparc.com` |

Quote it in the shell, since it contains `*`.

| Flag | Default | Meaning |
|---|---|---|
| `-wait` | `1s` | Delay between requests. The Wayback Machine rate-limits harder than archive.org's download servers. |
| `-retries` | `8` | How many times to retry a request that failed with 429, a 5xx status, a network error or the Wayback Machine's "Temporarily Offline" page, as for `archiveorg`. |
| `-retry-failed` | `false` | Try captures again that earlier runs gave up on: refused by the Wayback Machine (e.g. 403 for excluded sites, 404 for captures its index lists but its storage can't find), or truncated in the archive. |

## What gets stored

Captures are listed through the [CDX
API](https://github.com/internetarchive/wayback/tree/master/wayback-cdx-server),
and each one is fetched in the `id_` playback mode
(`https://web.archive.org/web/<timestamp>id_/<url>`), which serves the bytes
the site originally sent: no Wayback toolbar, no rewritten links, no
injected scripts.

- **Errors are filtered out.** Only captures archived with status 200 are
  listed; redirects, 404 pages and the like are never stored. A response
  without the `Memento-Datetime` header that real playbacks carry (such as
  the maintenance page the Wayback Machine serves with status 200 while
  it's down) is retried, never stored.
- **Identical versions are stored once.** The CDX API leaves out
  consecutive captures with the same content digest, and captures whose
  digest matches a version already stored (A, B, A again) are skipped
  without being downloaded. After downloading, the content's own SHA-1 is
  compared as well, which catches the same bytes listed under a different
  digest.
- **Versions live side by side, not per date.** Files land at
  `<destdir>/<host>/<path>`, laid out as for the `http` method (`/` →
  `index.html`, query string kept in the name). The URL's plain path holds
  the content of its newest capture; every other distinct version sits
  next to it as `<name>@<timestamp>.<ext>`, the timestamp being when that
  content was first captured:

  ```
  www.sparc.com/standards/
      index.html                     content as of the newest capture
      index@20010513211510.html      an older, different version
      index@20030307052459.html
      V8.pdf                         only ever captured with one content
  ```

  A URL with a single distinct version is just a plain file. When a later
  run finds a newer version, the previous one moves to its `@timestamp`
  name and the new one takes the plain name. If a page reverts to older
  content, the plain name shows that content again.
- **Spellings are merged.** `http://www.sparc.com:80/standards/`,
  `https://sparc.com/standards/` and `https://www.sparc.com/standards/`
  are one URL to the CDX API, and their captures are stored in one place,
  under the host spelled the way the source URL spells it.
- **Sorted directory listings are skipped.** A server-generated listing
  re-sorted by a column (Apache's `/dir/?M=D`, `/dir/?C=N;O=D`, Caddy's
  `?sort=name&order=asc`) is the same listing as `/dir/` in another order,
  so only `/dir/` itself is stored.
- **Directory pages.** A prefix query on the CDX API also lists siblings
  (`/standards.html`, `/standards-old/` for `/standards/*`); those are left
  out. A URL that is also a directory (`/standards/sub` next to
  `/standards/sub/x.txt`) is stored as `sub/index.html`.
- **Timestamps.** Each file's mtime is the `Last-Modified` the site sent at
  capture time, if any, otherwise the capture time.

## Re-runs

Every listed capture and what became of it (stored, duplicate, refused,
failed) is kept in `<destdir>/.wayback.db`. A re-run lists captures again
but downloads only the ones not handled yet, so it's cheap to run
periodically to pick up new captures. A capture that still fails after
the retries makes the run exit with an error at the end, after everything
else is done, and is retried on the next run. Captures refused with a 4xx,
and captures that are truncated in the archive itself (their playback
breaks off at the same byte twice in a row, which some old captures of
large files do), are recorded as failed without failing the run, and are
retried only with `-retry-failed`.

A download that receives nothing for 2 minutes is aborted and retried, so
a stalled transfer can't hang the run.

With the config file's default destination, captures land in
`<destdir>/wayback/<host>/...`, apart from what the `http` method mirrors
from live sites.
