# Origin of this code

This crate holds parts of **google-home-cli** (`ghome`) by piekstra, MIT
licensed (see `LICENSE`):

- Repository: https://github.com/piekstra/google-home-cli
- Commit: `ae82aa51c4395df2487d0f47934405ce0e39f9e8` (version 0.10.0)
- With `gateway.patch` (included here) applied: the patch CLIProxyAPI's image applied to that
  commit (credential from the environment instead of the keychain, earlier
  read-backs after a change, the home graph kept for 30 minutes).

It depends on `pk-cli-core` and `pk-cli-mcp` from
https://github.com/piekstra/cli-common (MIT OR Apache-2.0), pinned to commit
`0aa4887ae7313ae258a3283986b82d1bd4518a7b` (tag v0.29.0, the version the
commit above builds against), without their stdio/HTTP server and keychain
features.

## Files

| File | From | Changes |
| --- | --- | --- |
| `src/homegraph.rs`, `src/traits.rs`, `src/color.rs` | `src/` | none |
| `src/mcp.rs`, `src/mcp/tests.rs` | `src/` (patched) | The account comes with each call (`Account`, `LiveSource::new`) instead of the config file and the keychain; the server's instructions and sign-in remedy name the gateway's dashboard (`Server::hosted`); the kept home graph is keyed by account too; the keychain error branch and its tests are gone, and tests for a missing or partial account are added. |
| `src/session.rs` | `src/session.rs` (patched) | Rewritten around the patch's environment path: no keychain, config or refresh lock; the bearer is cached in the process by master token; the auth endpoint can be replaced in tests. |
| `src/foyer.rs` | `src/foyer.rs` | Only what the tools use (`call`, `write`); no credential store; the HTTP client is built here instead of by pk-cli-http; auth errors say to link the account again. |
| `src/gpsoauth.rs` | `src/gpsoauth.rs` | The auth endpoint is a parameter. |
| `tests/fixtures/` | `tests/fixtures/` | `get-home-graph.json` (unused here) left out; README adjusted |
| `src/lib.rs`, `src/tests.rs` | new | The C API and the login of the plugin's sign-in (`ghome auth login` without the keychain). |

The rest of google-home-cli (the CLI, routines, speakers, casting, audits,
gRPC) is not used by the tools and is not included.
