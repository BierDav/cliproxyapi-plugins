//! The MCP tools of google-home-cli (`ghome mcp`) behind a small C API, for the Go plugin that
//! serves them through the gateway (`googlehome/`). See NOTICE.md for what is vendored and what
//! changed.
//!
//! Every function takes and returns NUL-terminated UTF-8 JSON. A returned string belongs to the
//! caller, who hands it back to [`ghome_free`]. No function keeps a pointer it was given, and a
//! panic never crosses the boundary: it becomes an error answer.
//!
//! | Function | Takes | Returns |
//! |---|---|---|
//! | `ghome_describe()` | | `{"server": serverInfo, "instructions", "tools": [Tool, …]}` |
//! | `ghome_call(params, account)` | `tools/call` params (`{"name", "arguments"}`) and the linked account (`null` for none) | `{"result": CallToolResult}`, or `{"error": {"code", "message"}}` for an unknown tool |
//! | `ghome_login(request)` | `{"email", "token", "android_id"?}`: an `oauth2_4/…` oauth_token, or an `aas_et/…` master token with the android_id it was minted for | `{"account": {"email", "master_token", "android_id"}, "homes": [name, …]}`, or `{"error": {"kind", "message"}}` |
//!
//! Calls block on Google's answers (a write waits for its read-backs, up to about 90 s), so the
//! caller runs them off any thread that must stay responsive. Calls may run concurrently.

use std::ffi::{c_char, CStr, CString};
use std::panic::{catch_unwind, AssertUnwindSafe};

use pk_cli_core::CliError;
use pk_cli_mcp::{ErrorKind, Toolset};
use serde::Deserialize;
use serde_json::{json, Value};

#[allow(dead_code)]
mod color;
mod foyer;
#[allow(dead_code)]
mod gpsoauth;
#[allow(dead_code)]
mod homegraph;
pub mod mcp;
mod session;
#[allow(dead_code)]
mod traits;

use mcp::{Account, GhomeTools, LiveSource, Platform, Source};

/// The CLI's name, which the server reports as its own.
pub const BIN: &str = "ghome";

/// `ghome_describe`'s answer.
pub fn describe() -> Value {
    let tools = GhomeTools::new(LiveSource::new(None));
    let mut out = pk_cli_mcp::tools_list_json(&tools);
    out["server"] = tools.server().server_info_json();
    out["instructions"] = Value::String(pk_cli_mcp::instructions(&tools));
    out
}

/// `ghome_call`'s answer.
pub fn call(params: &Value, account: Option<Account>) -> Value {
    let tools = GhomeTools::new(LiveSource::new(account));
    match pk_cli_core::block_on(pk_cli_mcp::call_tool_json(&tools, params)) {
        Ok(result) => json!({ "result": result }),
        Err(error) => json!({ "error": error }),
    }
}

#[derive(Debug, Default, Deserialize)]
pub struct LoginRequest {
    #[serde(default)]
    pub email: String,
    /// An `oauth2_4/…` oauth_token, or an `aas_et/…` master token.
    #[serde(default)]
    pub token: String,
    /// With a master token: the Android id it was minted for.
    #[serde(default)]
    pub android_id: Option<String>,
    /// Test endpoints in place of Google's.
    #[serde(default)]
    pub auth_url: Option<String>,
    #[serde(default)]
    pub foyer_base: Option<String>,
}

/// `ghome auth login`, without the keychain: exchange an oauth_token for a master token (on a
/// new Android id), or take a master token as it is, then check it by reading the home graph.
pub fn login(req: LoginRequest) -> Result<Value, CliError> {
    let email = req.email.trim().to_string();
    if email.is_empty() || !email.contains('@') {
        return Err(CliError::Usage(
            "the Google account's email is required".into(),
        ));
    }
    let token = req.token.trim().to_string();
    let auth_url = req.auth_url.as_deref().unwrap_or(gpsoauth::AUTH_URL);
    let (master, android_id) = if token.starts_with(gpsoauth::MASTER_TOKEN_PREFIX) {
        let android_id = req
            .android_id
            .as_deref()
            .map(str::trim)
            .filter(|id| !id.is_empty())
            .ok_or_else(|| {
                CliError::Usage(
                    "a master token needs the android_id it was minted for (in ghome's config.json)"
                        .into(),
                )
            })?
            .to_string();
        (token, android_id)
    } else if token.starts_with(gpsoauth::OAUTH_TOKEN_PREFIX) {
        let android_id = gpsoauth::new_android_id();
        let client = foyer::client_builder()
            .build()
            .map_err(|e| CliError::Other(format!("failed to build HTTP client: {e}")))?;
        let master =
            gpsoauth::exchange_oauth_token(&client, auth_url, &token, &android_id, &email)?;
        (master, android_id)
    } else {
        return Err(CliError::Usage(format!(
            "expected an oauth_token ({}…) or a master token ({}…)",
            gpsoauth::OAUTH_TOKEN_PREFIX,
            gpsoauth::MASTER_TOKEN_PREFIX
        )));
    };
    let account = Account {
        email,
        master_token: master,
        android_id,
        home: None,
        foyer_base: req.foyer_base,
        auth_url: req.auth_url,
    };
    let homes = LiveSource::new(Some(account.clone())).open()?.homes()?;
    Ok(json!({
        "account": {
            "email": account.email,
            "master_token": account.master_token,
            "android_id": account.android_id,
        },
        "homes": homes.iter().map(|h| h.name.clone()).collect::<Vec<_>>(),
    }))
}

fn login_answer(req: LoginRequest) -> Value {
    match login(req) {
        Ok(answer) => answer,
        Err(e) => json!({ "error": {
            "kind": ErrorKind::from_exit_code(e.exit_code()).code(),
            "message": e.to_string(),
        }}),
    }
}

// ---- the C API ------------------------------------------------------------------------

/// The C string at `ptr` as JSON; a null pointer is `null`.
///
/// # Safety
/// `ptr` is null or a NUL-terminated string that stays valid for the call.
unsafe fn read_json(ptr: *const c_char) -> Result<Value, String> {
    if ptr.is_null() {
        return Ok(Value::Null);
    }
    // SAFETY: per the contract.
    let text = unsafe { CStr::from_ptr(ptr) }
        .to_str()
        .map_err(|_| "the argument is not UTF-8".to_string())?;
    serde_json::from_str(text).map_err(|e| format!("the argument is not JSON: {e}"))
}

fn hand_out(answer: &Value) -> *mut c_char {
    // serde_json escapes control characters, so the text holds no NUL.
    CString::new(answer.to_string())
        .unwrap_or_default()
        .into_raw()
}

/// Runs `f`, turning a panic into an error answer.
fn guarded(f: impl FnOnce() -> Value) -> *mut c_char {
    let answer = catch_unwind(AssertUnwindSafe(f)).unwrap_or_else(|_| {
        json!({ "error": { "code": -32603, "kind": "other", "message": "the ghome library failed (a panic)" } })
    });
    hand_out(&answer)
}

fn bad_argument(message: String) -> Value {
    json!({ "error": { "code": -32602, "kind": "usage", "message": message } })
}

/// The server's description and its tools. Free the answer with [`ghome_free`].
#[no_mangle]
pub extern "C" fn ghome_describe() -> *mut c_char {
    guarded(describe)
}

/// One `tools/call`. Free the answer with [`ghome_free`].
///
/// # Safety
/// Each argument is null or a NUL-terminated string that stays valid for the call.
#[no_mangle]
pub unsafe extern "C" fn ghome_call(params: *const c_char, account: *const c_char) -> *mut c_char {
    guarded(|| {
        // SAFETY: forwarded contract.
        let (params, account) = match unsafe { (read_json(params), read_json(account)) } {
            (Ok(params), Ok(account)) => (params, account),
            (Err(e), _) | (_, Err(e)) => return bad_argument(e),
        };
        let account = match account {
            Value::Null => None,
            other => match serde_json::from_value::<Account>(other) {
                Ok(account) => Some(account),
                Err(e) => return bad_argument(format!("invalid account: {e}")),
            },
        };
        call(&params, account)
    })
}

/// Links an account: see the module docs. Free the answer with [`ghome_free`].
///
/// # Safety
/// `request` is null or a NUL-terminated string that stays valid for the call.
#[no_mangle]
pub unsafe extern "C" fn ghome_login(request: *const c_char) -> *mut c_char {
    guarded(|| {
        // SAFETY: forwarded contract.
        match unsafe { read_json(request) }
            .and_then(|v| serde_json::from_value::<LoginRequest>(v).map_err(|e| e.to_string()))
        {
            Ok(req) => login_answer(req),
            Err(e) => bad_argument(e),
        }
    })
}

/// Frees a string this library returned.
///
/// # Safety
/// `ptr` is null or a string from this library, not yet freed.
#[no_mangle]
pub unsafe extern "C" fn ghome_free(ptr: *mut c_char) {
    if !ptr.is_null() {
        // SAFETY: per the contract, it came from `CString::into_raw`.
        drop(unsafe { CString::from_raw(ptr) });
    }
}

#[cfg(test)]
mod tests;
