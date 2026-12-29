# CLIProxyAPI plugins

Provider and MCP plugins share one Go module and a native C ABI. Start in
the relevant plugin's README. Put reusable host integration in `framework/`.
Check [the MCP contract](MCP-PLUGINS.md) before changing tool exposure or
host callbacks. Use synthetic account data for tests.

Use the plugin's Makefile for focused checks (`make -C <plugin> test`).
Run `make test` across plugins for framework or ABI changes. The
[root README](README.md) describes native build dependencies and releases.
