# gcrab.com — the static search and AI-visibility files

Everything in this `site/` folder is static and public. Nothing here is secret.
These are the files that make gcrab.com findable by search engines and readable
by AI assistants, plus a draft security page that is not published yet.

The server-side specifics — web root, web server config, backup locations and
rollback commands — are deliberately not in this repo. They live in a private
note on the host that serves the site.

## What each file is

| File | Served at | Live |
|---|---|---|
| `robots.txt` | `/robots.txt` | yes |
| `sitemap.xml` | `/sitemap.xml` | yes |
| `llms.txt` | `/llms.txt` | yes |
| `llms-full.txt` | `/llms-full.txt` | yes |
| `favicon.svg` | `/favicon.svg` | yes |
| `og.png` | `/og.png` | yes |
| `og.svg` | not served — the source `og.png` is rendered from | — |
| `head-snippet.html` | replaces the home page `<head>` block | yes |
| `security.html` | `/security.html` | **no — draft** |

Every file in this folder except `security.html` is byte-identical to the
deployed copy.

Requirements the web server has to meet, however it is configured: the `.txt`
files answer as `text/plain; charset=utf-8`, `sitemap.xml` as
`application/xml`, and `/dl/sha256sums` redirects to `/dl/SHA256SUMS`, which is
the file `install.sh` actually reads.

## Verifying what is live

```sh
for p in / /robots.txt /sitemap.xml /llms.txt /llms-full.txt /favicon.svg \
         /og.png /dl/SHA256SUMS /dl/sha256sums; do
  curl -s -o /dev/null -w "%{http_code} %{content_type} $p\n" -L "https://gcrab.com$p"
done
```

All 200 (`/dl/sha256sums` via its redirect). Then confirm the page source has
the canonical link, the `og:` tags and the JSON-LD block, and that the JSON-LD
parses.

## The link-preview image (`og.png`) — live since 28 Dec 2026

Before this, the home page had no `og:image`, so every link to gcrab.com —
Slack, X, LinkedIn, Discord, iMessage — rendered as a bare text card.

- `og.svg` is the source. It is built from the mark in `favicon.svg` and the
  site's own palette (`--paper #0c100e`, `--ink #e2ebe4`, `--ok #3ddc84`,
  `--muted #8a978d`, `--rule #28322b`), with the live `<h1>` as the headline.
  It is set in DejaVu Sans Condensed rather than the site's IBM Plex, because
  Plex was not available where it was rendered; re-render with Plex for an
  exact brand match.
- `og.png` is 1200x630, 77 KB, rendered from `og.svg` with `rsvg-convert`.
- `head-snippet.html` carries `og:image` with its type, width, height and alt,
  `twitter:image` and its alt, and `twitter:card` raised from `summary` to
  `summary_large_image` so the card renders wide instead of as a thumbnail.

X, LinkedIn and Slack cache previews hard. Links shared before this change keep
showing the old text-only card until they are re-scraped in each platform's
preview debugger.

### Two corrections that went with it

**`tamper-evident` was an overclaim.** The `og:description` and
`twitter:description` both said "a tamper-evident event log". `SECURITY.md`
says the opposite in as many words: "**The event log is not tamper-evident
against an attacker who already has filesystem access.**" The chain is unkeyed
and lives in the same file it protects. Both descriptions now say "an
append-only, hash-chained event log", which is what the JSON-LD already said
and what the code actually does. This matters more than ordinary copy: a social
description is the sentence assistants and search engines quote back.

**A build instruction had been published on the home page.** The deployed
`index.html` contained, verbatim, the comment that used to head
`head-snippet.html`: `<!-- Paste inside <head> of https://gcrab.com/ ... -->`.
Harmless to ranking, since comments are not indexed, but it was internal
maintenance text on the front page. The comment is gone from
`head-snippet.html` so it cannot be pasted again, and gone from the live page.

### What was deliberately not changed

- **No docs pages were added to the sitemap.** There are none to add: `/` is
  the only HTML page on the host, and the docs `llms.txt` links are on
  `raw.githubusercontent.com`. A sitemap may only list URLs on its own host, so
  adding them would make the file invalid rather than more discoverable. The
  reasoning is in a comment in `sitemap.xml`.
- **No `SoftwareApplication` JSON-LD was added.** It was already live and
  correct, with `SoftwareApplication`, `Offer` and `SoftwareSourceCode` in one
  `@graph`. Only an `image` property was added, pointing at `og.png`.
- Two icon files are live, `/favicon.svg` and `/gcrab-favicon.svg`, and the
  head references both. Both answer 200, so nothing is broken; worth tidying to
  one, but not part of this change.

## The security page (`security.html`) — a draft, not published

`security.html` needs no web server change: it is a plain file served at
`/security.html`, and it reuses the home page's own stylesheet verbatim, so it
reads as the same site rather than a lookalike.

Publishing it is a public act and has not been done. It would mean copying the
file into the site and, in the same change, adding it back to `sitemap.xml` and
to the Docs list in `llms.txt`, then linking it from the home page footer,
which is the smallest sensible slot. Both references were removed on
28 Dec 2026 for the same reason: neither a sitemap nor an llms.txt should point
at a URL that answers 404.

Before publishing, check the page still matches `SECURITY.md` and the code. Its
claims were checked against the source on 27 Dec 2026, at `main` = `f64d728`
plus the `SECURITY.md` hash-chain correction in PR #32. It has **not** been
opened in a browser, so it has been checked for well-formedness and content,
not for how it looks.

## The discovery fixes — live since 28 Dec 2026

Three changes went live at 10:43 UTC on 28 Dec 2026: shorter descriptions, a
robots directive, and `llms.txt` brought level with `main`. Two files were
copied and nothing else was touched.

### 1. Shorter descriptions

Google truncates a result snippet near 160 characters; the deployed ones ran to
215 and 207, so the tail was being cut mid-sentence. All three are now 160 or
fewer, with the distinguishing words first:

| tag | was | now |
|---|---|---|
| `description` | 215 | **158** |
| `og:description` | 207 | **152** |
| `twitter:description` | 158 | **147** |

Each still leads with "Self-hosted AI agent" and the two things that actually
set gcrab apart — an exec policy it can't disable, and approvals enforced
outside the model. None of them claims the log is tamper-evident.

### 2. A robots directive

```html
<meta name="robots" content="index, follow, max-snippet:-1, max-image-preview:large">
```

`max-snippet:-1` lets a search engine quote as much of the page as it wants
instead of a clipped default, and `max-image-preview:large` lets the card image
run full width. This matches what the other sites in the portfolio already
send; the gcrab home page sent no robots tag at all.

### 3. `llms.txt` brought up to date with `main`

`site/llms.txt` is now a verbatim copy of the repo's root `llms.txt`. This
closes the drift noted before: the deployed copy predated `web_search`,
`web_fetch` and the stdio MCP client, so it still told AI assistants that gcrab
has no MCP support and no browser automation. The new text describes all three
as on `main` but not yet in a release, which is accurate, and it links only
`https://gcrab.com/`, which answers 200.

### Exactly what was copied

Two files, both from this folder, into the place the site is served from:

1. `llms.txt` -> `/llms.txt` — a straight file replacement, nothing else
   changed. The repo's root `llms.txt` and this copy are byte-identical, so
   either can be the source.
2. `head-snippet.html` -> the home page `<head>` — **replacing** the existing
   block, not appended alongside it. The home page went from 31,057 to 31,018
   bytes.

**The one trap, for next time.** The home page carried a
`<meta name="description">` of its own, from before this snippet existed, and
`head-snippet.html` now carries the description too. Pasting the snippet would
have left the page with **two** description tags, and search engines pick one
unpredictably, so the old tag came out in the same edit. Anyone re-applying the
snippet has to do the same, and the same goes for the robots tag if one is ever
added to the page by hand.

Nothing else changed: no file was deleted, `og.png` and `sitemap.xml` were
untouched, and no web server configuration was involved.

### Checks, and what they returned

```sh
curl -s https://gcrab.com/ | grep -oE '<meta name="(description|robots)"[^>]*>'
curl -s -o /dev/null -w "%{http_code} %{content_type}\n" https://gcrab.com/llms.txt
```

One description tag, not two; the robots tag present; `llms.txt` 200 and
`text/plain; charset=utf-8`. Then confirm the description is 160 characters or
fewer and that `llms.txt` mentions the MCP client.

On 28 Dec all of that held: one description tag at 158 characters, one robots
tag, `og:description` 152 and `twitter:description` 147, the JSON-LD still
parsing to `SoftwareApplication` and `SoftwareSourceCode`, `og.png` serving at
1200x630 with its hash unchanged, `llms.txt` 200 as `text/plain; charset=utf-8`
and byte-identical to the repo's root copy, `sitemap.xml` parsing with its one
URL at 200, `robots.txt` byte-identical to before, and made-up paths still
404.

## Each release

Update `softwareVersion` and `downloadUrl` in the JSON-LD, the "Current
release" line in `llms.txt` (here and at the repo root), and the sitemap
`lastmod`; regenerate `llms-full.txt` from `README.md` and `SECURITY.md`. If
the version is shown on the card, re-render `og.png` from `og.svg` too.
