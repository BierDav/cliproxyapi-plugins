//! matrix-mcp's Matrix client, E2EE and tools as a library for the
//! cliproxyapi-matrix plugin.
//!
//! The modules under `vendor/matrix-mcp/src` are matrix-mcp's own source,
//! unmodified (see `NOTICE`). They are compiled here as crate-root modules so
//! their `crate::` paths resolve as in matrix-mcp. matrix-mcp's HTTP server,
//! OAuth resource server and MAS introspection (`main.rs`, `setup.rs`,
//! `session*.rs`, `telemetry.rs`) are left out: the CLIProxyAPI MCP gateway
//! authenticates callers, and the plugin passes the linked account in.
//!
//! [`instance`] drives matrix-mcp's `MatrixMcpService` in process, and
//! [`ffi`] is the small C API the Go plugin calls.

// As in matrix-mcp's main.rs: matrix-sdk's futures nest deeply.
#![recursion_limit = "512"]

#[path = "../vendor/matrix-mcp/src/attachment.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod attachment;
#[path = "../vendor/matrix-mcp/src/audit.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod audit;
#[path = "../vendor/matrix-mcp/src/audit_room.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod audit_room;
#[path = "../vendor/matrix-mcp/src/auth.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod auth;
#[path = "../vendor/matrix-mcp/src/channel.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod channel;
#[path = "../vendor/matrix-mcp/src/config.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod config;
#[path = "../vendor/matrix-mcp/src/content_sandbox.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod content_sandbox;
#[path = "../vendor/matrix-mcp/src/device_identity.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod device_identity;
#[path = "../vendor/matrix-mcp/src/key_backup_gate.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod key_backup_gate;
#[path = "../vendor/matrix-mcp/src/last_used.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod last_used;
#[path = "../vendor/matrix-mcp/src/managed_device.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod managed_device;
#[path = "../vendor/matrix-mcp/src/mas.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod mas;
#[path = "../vendor/matrix-mcp/src/matrix_client.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod matrix_client;
#[path = "../vendor/matrix-mcp/src/mcp.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod mcp;
#[path = "../vendor/matrix-mcp/src/metrics.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod metrics;
#[path = "../vendor/matrix-mcp/src/oauth_metadata.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod oauth_metadata;
#[path = "../vendor/matrix-mcp/src/rate_limit.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod rate_limit;
#[path = "../vendor/matrix-mcp/src/token_introspect.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod token_introspect;
#[path = "../vendor/matrix-mcp/src/url_safety.rs"]
#[rustfmt::skip]
#[allow(dead_code, unused_imports, unknown_lints, clippy::all, clippy::pedantic, clippy::nursery)]
mod url_safety;

pub mod ffi;
pub mod instance;
