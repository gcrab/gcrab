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
| `favicon.svg` | `/favicon.svg` | yes | (no longer linked from index.html)
| `favicon-16.png`, `favicon-32.png`, `favicon-48.png` | `/favicon-16.png` etc. | from 30 Dec 2026: text mascot `°g°` (16 px) and `(°g°)` (32, 48 px) on navy |
| `og.png` | `/og.png` | yes |
| `og.svg` | not served — the source `og.png` is rendered from | — |
| `head-snippet.html` | already inside `index.html`; kept as the reference copy | yes (old text) |
| `index.html` | `/` — the parent-facing home page with the `(V)_(°g°)_(V)` mascot | 30 Dec 2026 |
| `security.html` | `/security.html` | **no — draft** |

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

## Known drift: `llms.txt`

The files here mirror what gcrab.com serves today, not what `main` says. The
repo's root `llms.txt` has moved ahead: it now describes `web_search`,
`web_fetch` and the stdio MCP client as on main but unreleased, and it no
longer lists MCP and browser automation as unsupported. The copy served at
`/llms.txt` still carries the older text.

That is deliberate — this folder records what is live — but it means AI
assistants reading `https://gcrab.com/llms.txt` are told gcrab has no MCP
support, which is no longer true of `main`. Worth closing at the next release,
when `llms.txt` and `llms-full.txt` are regenerated and deployed together.

## Each release

Update `softwareVersion` and `downloadUrl` in the JSON-LD, the "Current
release" line in `llms.txt` (here and at the repo root), and the sitemap
`lastmod`; regenerate `llms-full.txt` from `README.md` and `SECURITY.md`. If
the version is shown on the card, re-render `og.png` from `og.svg` too.

## The young-creators home page (`index.html`) — prepared, not live

Prepared 28 Dec 2026 on a local branch, not pushed: the positioning would be
public on GitHub before the site. Clay chose "kids first" as gCrab's main
positioning on 28 Dec 2026; going live still waits on his yes.

`index.html` is the redesign Clay sent (self-contained: inline CSS, inline
script, a canvas animation, no outside requests) with four wording fixes where
the page claimed more than the code does, and this folder's search head pasted
under its `<title>`:

- "Tamper-evident history" -> "Hash-chained history" (SECURITY.md: not
  tamper-evident against an attacker with filesystem access).
- "≤ 8K" -> "8K", and the card says 8K tokens is the default budget
  (`agent.context_budget_tokens`, minimum 1,000, no maximum).
- The runtime note adds that the embedding API (`harness`) is experimental and
  not in a release; v0.2.0 (Sep 10) predates it.
- "Makerling" -> "Maker apps": Makerling is only a possible future name for
  Inventling, not a product.

Shipping it replaces `/` and, in the same change, `/llms.txt`,
`/llms-full.txt`, `/sitemap.xml` and `/og.png` from this folder. `og.png` is
rendered from `og.svg` (Inter, page palette); re-scrape link previews after.

It also carries an install section (`#install`, added 28 Dec 2026 at Clay's
"Add install first"): the same `install.sh` command, the three setup commands
and the `/dl/` download links as the old page, so the README's
`https://gcrab.com/#install` link still lands on install steps. The old
comparison table is not carried over.
