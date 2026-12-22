# Library

`cliproxyapi-library.so` is an MCP server that lets agents find documents
(books, articles, papers) in library sources and download them. The host's MCP
gateway serves it as the upstream `library`, so agents call
`library__library_search` and so on through `/mcp` with their client API key.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). Other hosts
load the plugin but never expose its tools.

## Tools

The tools are source-agnostic; each source is a backend (package
`librarymcp`). Item IDs look like `<source>:<native id>` and are opaque to
agents.

| Tool | Purpose |
| --- | --- |
| `library_sources` | The configured sources, the filters and formats each supports, and account state (signed in, downloads today / daily limit). |
| `library_search` | Free-text search (title, author, ISBN, keywords) with optional `formats`, `languages` (English names or ISO 639-1 codes), `year_from`, `year_to`, `exact_match`, `page`, `page_size`. A failing source is reported per source without failing the others. |
| `library_get` | Full metadata of one item: plain-text description, identifiers (ISBN, MD5, SHA-256), format and size. |
| `library_download` | Saves the item's file in `download_dir` on the host and returns its path, size and SHA-256. Published checksums are verified and existing files are never overwritten. `inline: true` also returns the file in the result (up to `max_inline_mb`), for agents that cannot read the host's disk. |

## Z-Library

- Uses the EAPI, the JSON API of the Z-Library mobile apps. Search and
  metadata work without an account; downloads need one and count against its
  daily limit, which `library_sources` reports.
- Signs in with email and password on demand and again when the session
  expires, or uses an existing session (`remix_userid` / `remix_userkey`).
- Z-Library changes domains often and puts some behind an anti-bot wall that
  answers with HTML. The plugin tries `zlibrary_base_urls` in order, skips
  origins that do not answer with JSON and keeps using the first one that
  works. It does not try to pass anti-bot challenges.
- The session cookies go only to those origins, never to the hosts that
  signed download links point at.

## Configuration

```yaml
plugins:
  configs:
    cliproxyapi-library:
      enabled: true
      priority: 1
      download_dir: /data/library          # default: <temp dir>/cliproxyapi-library
      max_download_mb: 512
      max_inline_mb: 8                     # negative disables inline results
      zlibrary_base_urls: "https://z-library.sk,https://z-library.ec,https://z-lib.gd"
      zlibrary_email: you@example.com      # or zlibrary_user_id + zlibrary_user_key
      zlibrary_password: "..."
```

The account currently lives in the plugin configuration. Moving it to a
credential linked from the dashboard is planned.

## Build

```sh
make -C library test
make -C library build    # library/dist/cliproxyapi-library.so
```
