//! The C API, the description the gateway lists and the login, against a stub of Google's auth
//! endpoint and of Foyer on 127.0.0.1. Nothing here reaches Google.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::{Arc, Mutex};

use super::*;

/// The input schemas and descriptions of the `googlehome__*` tools the gateway served from
/// `ghome mcp` before the plugin: the plugin must list the same.
fn live_tools() -> Value {
    json!([
        {"name": "ghome_devices", "description": "Lists the devices in the user's Google Home, changing nothing. Use it to find a device's exact name and what the tools can change on it. Returns items with name, kind, room, online and controls (empty when a tool cannot change it), plus returned, next_cursor and note.", "inputSchema": {"properties": {"cursor": {"description": "The `next_cursor` of the previous page of this same query, to continue it; omit for the first page.", "type": "string"}, "limit": {"description": "Most records to return, 1 to 200 (default 25).", "maximum": 200, "minimum": 1, "type": "integer"}, "name": {"description": "Filter: only names containing this text.", "type": "string"}, "response_format": {"description": "`concise` (default): the fields a person reads. `detailed`: adds ids, timestamps and provider detail.", "enum": ["concise", "detailed"], "type": "string"}, "room": {"description": "Filter: only rooms whose name contains this text.", "type": "string"}}, "type": "object"}},
        {"name": "ghome_device_state", "description": "Reads one device's current state, changing nothing. Use it to answer whether a light is on or a door is locked. Returns name, room, online, power, brightness, color_temp_k, color and locked; a field the device did not report is absent.", "inputSchema": {"additionalProperties": false, "properties": {"device": {"description": "Its name, a unique part of it, or its id.", "type": "string"}, "response_format": {"description": "`concise` (default), or `detailed`: adds device_id, model and home.", "enum": ["concise", "detailed"], "type": "string"}}, "required": ["device"], "type": "object"}},
        {"name": "ghome_device_set", "description": "Turns one light, outlet or switch on or off, or sets a light's brightness, color temperature or color, only when the user asked for this now. It takes one device by its full name or id, and refuses a lock, a door and any other type. Returns device (the state read back), requested, confirmed (true when the read-back showed it) and note.", "inputSchema": {"additionalProperties": false, "maxProperties": 4, "minProperties": 2, "properties": {"brightness": {"description": "Brightness, 1 to 100; turns it on.", "maximum": 100, "minimum": 1, "type": "integer"}, "color": {"description": "A color name such as `warm white`, or `#rrggbb`. Not with color_temp_k.", "type": "string"}, "color_temp_k": {"description": "Color temperature in Kelvin, 1000 to 10000. Not with color.", "maximum": 10000, "minimum": 1000, "type": "integer"}, "device": {"description": "The one device: its full name or id, never part of a name.", "type": "string"}, "power": {"description": "`on` or `off`. `off` takes no other setting.", "enum": ["on", "off"], "type": "string"}}, "required": ["device"], "type": "object"}},
        {"name": "ghome_room_lights", "description": "Turns the lights of one room on or off, or sets their brightness, color temperature or color, only when the user asked for that room now. It takes one room by its full name or id and sends to its lights and nothing else in it. Returns room, requested, lights (each read back, with confirmed), confirmed (true when all show it), skipped and note.", "inputSchema": {"additionalProperties": false, "maxProperties": 4, "minProperties": 2, "properties": {"brightness": {"description": "Brightness, 1 to 100; turns them on.", "maximum": 100, "minimum": 1, "type": "integer"}, "color": {"description": "A color name such as `warm white`, or `#rrggbb`. Not with color_temp_k.", "type": "string"}, "color_temp_k": {"description": "Color temperature in Kelvin, 1000 to 10000. Not with color.", "maximum": 10000, "minimum": 1000, "type": "integer"}, "power": {"description": "`on` or `off`. `off` takes no other setting.", "enum": ["on", "off"], "type": "string"}, "room": {"description": "The one room: its full name or id, never part of a name.", "type": "string"}}, "required": ["room"], "type": "object"}}
    ])
}

#[test]
fn the_description_lists_the_tools_the_gateway_served() {
    let described = describe();
    let tools: Vec<Value> = described["tools"]
        .as_array()
        .unwrap()
        .iter()
        .map(|t| json!({"name": t["name"], "description": t["description"], "inputSchema": t["inputSchema"]}))
        .collect();
    assert_eq!(Value::Array(tools), live_tools());
    assert_eq!(described["server"]["name"], "ghome");
    let instructions = described["instructions"].as_str().unwrap();
    assert!(instructions.contains("dashboard"), "{instructions}");
    assert!(!instructions.contains("terminal"), "{instructions}");
    // The writes still ask the user first.
    for tool in described["tools"].as_array().unwrap() {
        let write = tool["annotations"]["readOnlyHint"] == false;
        assert_eq!(
            tool["_meta"]["anthropic/requiresUserInteraction"] == true,
            write,
            "{tool}"
        );
    }
}

/// What the stub saw: each request's path and body.
type Seen = Arc<Mutex<Vec<(String, String)>>>;

/// Google's auth endpoint at `/auth` and Foyer under `/foyer/`, on 127.0.0.1.
fn stub_google() -> (String, Seen) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let seen: Seen = Arc::default();
    let log = seen.clone();
    let graph = std::fs::read_to_string(format!(
        "{}/tests/fixtures/mcp-home-graph.json",
        env!("CARGO_MANIFEST_DIR")
    ))
    .unwrap();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(mut stream) = stream else { continue };
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let path = line.split(' ').nth(1).unwrap_or("").to_string();
            let mut length = 0;
            loop {
                let mut header = String::new();
                reader.read_line(&mut header).unwrap();
                if header.trim().is_empty() {
                    break;
                }
                if let Some(n) = header.to_ascii_lowercase().strip_prefix("content-length:") {
                    length = n.trim().parse().unwrap();
                }
            }
            let mut body = vec![0; length];
            reader.read_exact(&mut body).unwrap();
            let body = String::from_utf8_lossy(&body).to_string();
            log.lock().unwrap().push((path.clone(), body.clone()));
            let answer = if path == "/auth" && body.contains("oauth2_4%2Fbad") {
                "Error=BadAuthentication\n".to_string()
            } else if path == "/auth" && body.contains("service=ac2dm") {
                "Token=aas_et/dummy-minted-master\n".to_string()
            } else if path == "/auth" {
                format!("Auth=dummy-bearer\nExpiry={}\n", session::now_unix() + 3600)
            } else if path.ends_with("/GetHomeGraph") {
                graph.clone()
            } else {
                "{}".to_string()
            };
            let status = if answer.starts_with("Error=") {
                403
            } else {
                200
            };
            let _ = write!(
                stream,
                "HTTP/1.1 {status} X\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{answer}",
                answer.len()
            );
        }
    });
    (url, seen)
}

fn login_request(url: &str, token: &str, android_id: Option<&str>) -> LoginRequest {
    LoginRequest {
        email: "user@example.com".into(),
        token: token.into(),
        android_id: android_id.map(str::to_string),
        auth_url: Some(format!("{url}/auth")),
        foyer_base: Some(format!("{url}/foyer/")),
    }
}

#[test]
fn an_oauth_token_becomes_a_master_token_on_a_new_android_id_and_is_checked() {
    let (url, seen) = stub_google();
    let got = login(login_request(&url, "oauth2_4/dummy", None)).unwrap();
    assert_eq!(got["account"]["email"], "user@example.com");
    assert_eq!(got["account"]["master_token"], "aas_et/dummy-minted-master");
    let android_id = got["account"]["android_id"].as_str().unwrap();
    assert_eq!(android_id.len(), 16);
    assert!(!got["homes"].as_array().unwrap().is_empty(), "{got}");
    let seen = seen.lock().unwrap();
    let paths: Vec<&str> = seen.iter().map(|(p, _)| p.as_str()).collect();
    assert_eq!(paths[..2], ["/auth", "/auth"], "{paths:?}");
    assert!(
        paths[2].ends_with("StructuresService/GetHomeGraph"),
        "{paths:?}"
    );
    // Both exchanges carry the same Android id, as Google requires.
    assert!(seen[0].1.contains(&format!("androidId={android_id}")));
    assert!(seen[1].1.contains(&format!("androidId={android_id}")));
    assert!(seen[1]
        .1
        .contains("EncryptedPasswd=aas_et%2Fdummy-minted-master"));
}

#[test]
fn a_master_token_is_taken_with_its_android_id_and_checked() {
    let (url, seen) = stub_google();
    let got = login(login_request(
        &url,
        "aas_et/dummy-pasted-master",
        Some("0123456789abcdef"),
    ))
    .unwrap();
    assert_eq!(got["account"]["master_token"], "aas_et/dummy-pasted-master");
    assert_eq!(got["account"]["android_id"], "0123456789abcdef");
    let seen = seen.lock().unwrap();
    assert!(!seen.iter().any(|(_, body)| body.contains("service=ac2dm")));
    assert!(seen[0].1.contains("androidId=0123456789abcdef"));
}

#[test]
fn a_login_without_what_it_needs_is_refused_before_google() {
    let (url, seen) = stub_google();
    for (req, expect) in [
        (login_request(&url, "aas_et/dummy", None), "android_id"),
        (
            login_request(&url, "ya29.not-a-token", None),
            "expected an oauth_token",
        ),
        (
            LoginRequest {
                email: String::new(),
                ..login_request(&url, "oauth2_4/dummy", None)
            },
            "email",
        ),
    ] {
        let answer = login_answer(req);
        assert_eq!(answer["error"]["kind"], "usage", "{answer}");
        let message = answer["error"]["message"].as_str().unwrap();
        assert!(message.contains(expect), "{message}");
    }
    assert!(seen.lock().unwrap().is_empty());
}

#[test]
fn a_refused_oauth_token_is_an_auth_error() {
    let (url, _) = stub_google();
    let answer = login_answer(login_request(&url, "oauth2_4/bad", None));
    assert_eq!(answer["error"]["kind"], "auth", "{answer}");
    let message = answer["error"]["message"].as_str().unwrap();
    assert!(message.contains("BadAuthentication"), "{message}");
}

/// Calls `f` with C strings for `args` and returns its answer as JSON.
fn through_c(args: &[Option<&str>], f: impl Fn(&[*const c_char]) -> *mut c_char) -> Value {
    let owned: Vec<Option<CString>> = args
        .iter()
        .map(|a| a.map(|a| CString::new(a).unwrap()))
        .collect();
    let ptrs: Vec<*const c_char> = owned
        .iter()
        .map(|a| a.as_ref().map_or(std::ptr::null(), |a| a.as_ptr()))
        .collect();
    let out = f(&ptrs);
    assert!(!out.is_null());
    // SAFETY: a string this library returned, freed once.
    let text = unsafe { CStr::from_ptr(out) }.to_str().unwrap().to_string();
    unsafe { ghome_free(out) };
    serde_json::from_str(&text).unwrap()
}

#[test]
fn the_c_api_answers_json_for_every_input() {
    let described = through_c(&[], |_| ghome_describe());
    assert_eq!(described["tools"].as_array().unwrap().len(), 4);

    // SAFETY: valid or null C strings.
    let call = |args: &[Option<&str>]| through_c(args, |p| unsafe { ghome_call(p[0], p[1]) });
    let unknown = call(&[Some(r#"{"name":"ghome_nope"}"#), None]);
    assert_eq!(unknown["error"]["code"], -32602, "{unknown}");
    let unlinked = call(&[
        Some(r#"{"name":"ghome_devices","arguments":{}}"#),
        Some("null"),
    ]);
    assert_eq!(unlinked["result"]["isError"], true, "{unlinked}");
    let text = unlinked["result"]["content"][0]["text"].as_str().unwrap();
    assert!(
        text.starts_with("auth:") && text.contains("dashboard"),
        "{text}"
    );
    let bad_args = call(&[
        Some(r#"{"name":"ghome_device_set","arguments":{"device":"x","brightness":500}}"#),
        None,
    ]);
    assert_eq!(bad_args["result"]["isError"], true, "{bad_args}");
    let garbage = call(&[Some("{"), None]);
    assert_eq!(garbage["error"]["kind"], "usage", "{garbage}");
    let bad_account = call(&[Some(r#"{"name":"ghome_devices"}"#), Some(r#"{"email":1}"#)]);
    assert_eq!(bad_account["error"]["kind"], "usage", "{bad_account}");

    // SAFETY: as above.
    let login = through_c(&[None], |p| unsafe { ghome_login(p[0]) });
    assert_eq!(login["error"]["kind"], "usage", "{login}");
    unsafe { ghome_free(std::ptr::null_mut()) };
}

#[test]
fn a_linked_account_reaches_foyer_with_its_minted_bearer() {
    let (url, seen) = stub_google();
    let account = json!({
        "email": "user@example.com",
        "master_token": "aas_et/dummy-call-master",
        "android_id": "0123456789abcdef",
        "auth_url": format!("{url}/auth"),
        "foyer_base": format!("{url}/foyer/"),
    })
    .to_string();
    // SAFETY: valid C strings.
    let got = through_c(
        &[
            Some(r#"{"name":"ghome_devices","arguments":{}}"#),
            Some(&account),
        ],
        |p| unsafe { ghome_call(p[0], p[1]) },
    );
    assert_eq!(got["result"]["isError"], false, "{got}");
    let items = got["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap();
    assert!(!items.is_empty(), "{got}");
    let paths: Vec<String> = seen
        .lock()
        .unwrap()
        .iter()
        .map(|(p, _)| p.clone())
        .collect();
    assert_eq!(paths[0], "/auth", "{paths:?}");
    assert!(paths[1].ends_with("/GetHomeGraph"), "{paths:?}");
}
