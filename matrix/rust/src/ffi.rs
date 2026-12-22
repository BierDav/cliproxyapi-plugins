//! The C API of the library (`cliproxyapi_matrix.h`).
//!
//! One entry point takes a JSON request and returns a JSON answer, so the
//! interface stays three functions however many operations there are:
//!
//! ```text
//! request: {"op": "<operation>", ...}
//! answer:  {"ok": true, "result": <value>} | {"ok": false, "error": "<message>"}
//! ```
//!
//! | op | fields | result |
//! |---|---|---|
//! | `init` | `log_filter` | `null` |
//! | `list_tools` | | MCP `tools/list` result |
//! | `call_tool` | `account`, `settings`, `name`, `arguments` | MCP `CallToolResult` |
//! | `warm` | `account`, `settings` | `null` |
//! | `recover` | `account`, `settings`, `recovery_key` | `{"cross_signed", "key_backup_enabled"}` |
//! | `stop` | `user_id` | `null` |
//!
//! Calls block until done and may run concurrently from several threads.
//! Panics are caught and reported as errors.

use std::ffi::{CStr, CString, c_char};
use std::panic::{AssertUnwindSafe, catch_unwind};

use anyhow::{Context, Result, anyhow};
use serde::Deserialize;
use serde_json::{Value, json};

use crate::instance::{self, Account, Settings};

#[derive(Deserialize)]
struct Request {
    op: String,
    #[serde(default)]
    account: Option<Account>,
    #[serde(default)]
    settings: Option<Settings>,
    #[serde(default)]
    name: String,
    #[serde(default)]
    arguments: Value,
    #[serde(default)]
    recovery_key: String,
    #[serde(default)]
    user_id: String,
    #[serde(default)]
    log_filter: String,
}

impl Request {
    fn account(&self) -> Result<(&Account, &Settings)> {
        let account = self.account.as_ref().context("account is required")?;
        let settings = self.settings.as_ref().context("settings are required")?;
        Ok((account, settings))
    }
}

/// Run one JSON request (see the module documentation).
pub fn dispatch(raw: &str) -> Value {
    let answer = catch_unwind(AssertUnwindSafe(|| run(raw)))
        .unwrap_or_else(|_| Err(anyhow!("internal error (panic) in the Matrix library")));
    match answer {
        Ok(result) => json!({"ok": true, "result": result}),
        Err(error) => json!({"ok": false, "error": format!("{error:#}")}),
    }
}

fn run(raw: &str) -> Result<Value> {
    let request: Request = serde_json::from_str(raw).context("invalid request")?;
    match request.op.as_str() {
        "init" => {
            instance::init_logging(&request.log_filter);
            Ok(Value::Null)
        }
        "list_tools" => instance::list_tools(),
        "call_tool" => {
            let (account, settings) = request.account()?;
            instance::call_tool(account, settings, &request.name, request.arguments.clone())
        }
        "warm" => {
            let (account, settings) = request.account()?;
            instance::warm(account, settings).map(|()| Value::Null)
        }
        "recover" => {
            let (account, settings) = request.account()?;
            instance::recover(account, settings, &request.recovery_key)
        }
        "stop" => instance::stop(&request.user_id).map(|()| Value::Null),
        other => Err(anyhow!("unknown operation {other:?}")),
    }
}

/// Run one JSON request. `request` is a NUL-terminated UTF-8 string; the
/// answer is one too, owned by the caller, who frees it with
/// [`cpmx_free`].
///
/// # Safety
///
/// `request` must be null or point to a valid NUL-terminated string.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn cpmx_call(request: *const c_char) -> *mut c_char {
    let answer = if request.is_null() {
        json!({"ok": false, "error": "request is required"})
    } else {
        // SAFETY: the caller passes a valid NUL-terminated string.
        match unsafe { CStr::from_ptr(request) }.to_str() {
            Ok(raw) => dispatch(raw),
            Err(_) => json!({"ok": false, "error": "request is not UTF-8"}),
        }
    };
    // serde_json escapes control characters, so the text has no NUL.
    CString::new(answer.to_string())
        .unwrap_or_default()
        .into_raw()
}

/// Free an answer of [`cpmx_call`].
///
/// # Safety
///
/// `answer` must be null or a pointer [`cpmx_call`] returned, freed once.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn cpmx_free(answer: *mut c_char) {
    if !answer.is_null() {
        // SAFETY: the pointer came from CString::into_raw in cpmx_call.
        drop(unsafe { CString::from_raw(answer) });
    }
}

/// Stop every account and the runtime. Later calls start them again.
#[unsafe(no_mangle)]
pub extern "C" fn cpmx_shutdown() {
    let _ = catch_unwind(instance::shutdown);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bad_requests_are_errors_not_panics() {
        for (raw, want) in [
            ("not json", "invalid request"),
            (r#"{"op":"nope"}"#, "unknown operation"),
            (
                r#"{"op":"call_tool","name":"whoami"}"#,
                "account is required",
            ),
        ] {
            let answer = dispatch(raw);
            assert_eq!(answer["ok"], false, "{raw}");
            assert!(
                answer["error"].as_str().unwrap_or_default().contains(want),
                "{answer}"
            );
        }
    }

    #[test]
    fn lists_matrix_mcps_tools() {
        let answer = dispatch(r#"{"op":"list_tools"}"#);
        let tools = answer["result"]["tools"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        assert_eq!(tools.len(), 64, "{answer}");
        assert!(tools.iter().any(|t| t["name"] == "read_recent_messages"));
    }

    #[test]
    fn the_c_api_round_trips() {
        let request = CString::new(r#"{"op":"init","log_filter":"warn"}"#).unwrap_or_default();
        // SAFETY: a valid NUL-terminated string; the answer is freed once.
        let answer = unsafe { cpmx_call(request.as_ptr()) };
        let text = unsafe { CStr::from_ptr(answer) }
            .to_string_lossy()
            .into_owned();
        unsafe { cpmx_free(answer) };
        assert_eq!(text, r#"{"ok":true,"result":null}"#);
        // SAFETY: null is accepted.
        let answer = unsafe { cpmx_call(std::ptr::null()) };
        unsafe { cpmx_free(answer) };
    }
}
