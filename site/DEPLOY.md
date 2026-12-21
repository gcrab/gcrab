# Deploying the gcrab.com search and AI visibility files

Everything in this `site/` folder is static. Nothing here is secret.

## Steps

1. Copy into the gcrab.com web root (the directory that serves `/` and `/dl/`):
   - `robots.txt` -> `/robots.txt`
   - `sitemap.xml` -> `/sitemap.xml`
   - `llms.txt` -> `/llms.txt` (same text as the repo's root `llms.txt`)
   - `llms-full.txt` -> `/llms-full.txt`
   - `favicon.svg` -> `/favicon.svg` (the repo's `assets/logo.svg`)

   Serve the `.txt` files as `text/plain; charset=utf-8` and `sitemap.xml` as `application/xml`.
2. Paste the contents of `head-snippet.html` inside the `<head>` of the home page. Keep the existing `<title>` and meta description.
3. Make `/dl/sha256sums` answer. It 404s today; the real file is `/dl/SHA256SUMS`, which `install.sh` uses. Pick one:
   - In the downloads directory: `ln -s SHA256SUMS sha256sums` (the server must follow symlinks)
   - nginx: `location = /dl/sha256sums { return 301 /dl/SHA256SUMS; }`
   - Caddy: `redir /dl/sha256sums /dl/SHA256SUMS 301`
4. Check every URL:
   ```sh
   for p in / /robots.txt /sitemap.xml /llms.txt /llms-full.txt /favicon.svg /dl/SHA256SUMS /dl/sha256sums; do
     curl -s -o /dev/null -w "%{http_code} %{content_type} $p\n" -L "https://gcrab.com$p"; done
   ```
   All should be 200. Then check the page source shows the canonical link, the `og:` tags and the JSON-LD block, and that the JSON-LD parses.
5. Back up `index.html` before step 2. Rollback is restoring it and deleting the added files.

## Each release

Update `softwareVersion` and `downloadUrl` in the JSON-LD, the "Current release" line in `llms.txt` (here and at the repo root), and the sitemap `lastmod`, and regenerate `llms-full.txt` from `README.md` and `SECURITY.md`.
