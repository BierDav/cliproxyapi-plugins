//! The Foyer RPC client — the private API behind the Google Home app and
//! home.google.com, spoken as gRPC-web JSON.
//!
//! Every call is `POST <BASE><Service>/<Method>` with
//! `Content-Type: application/json+protobuf`; request and response bodies are
//! **positional JSON arrays** (protobuf field number N → array index N-1,
//! `null` for absent fields), not JSON objects. See `docs/api.md`.
//!
//! With a Bearer token, send **no** `X-Goog-Api-Key`: the web app's key
//! belongs to a different Google project than the Android app the bearer is
//! minted for, and Foyer rejects the mismatch with HTTP 400 `CONSUMER_INVALID`.

use std::time::Duration;

use pk_cli_core::transport::same_host_redirects;
use pk_cli_core::CliError;
use reqwest::blocking::{Client, ClientBuilder};
use serde_json::Value;

use crate::session::Session;

pub const BASE: &str =
    "https://googlehomefoyer-pa.clients6.google.com/$rpc/google.internal.home.foyer.v1.";
const CONTENT_TYPE: &str = "application/json+protobuf";
const X_USER_AGENT: &str = "grpc-web-javascript/0.1";

pub const STRUCTURES: &str = "StructuresService";
pub const GET_HOME_GRAPH: &str = "GetHomeGraph";

/// The client a credential goes out on: a bearer to Foyer, or a master or oauth token in a form
/// to Google's auth endpoint. A 307 or 308 would re-send that form, and reqwest strips no body, so
/// a redirect stays on its host.
///
/// Changed from google-home-cli: pk-cli-http's builder (user agent and 60 s timeout) inline.
pub fn client_builder() -> ClientBuilder {
    Client::builder()
        .user_agent(concat!("ghome/", env!("CARGO_PKG_VERSION")))
        .timeout(Duration::from_secs(60))
        .redirect(same_host_redirects())
}

/// Some clients6 endpoints prepend an XSSI guard line; strip it before parsing.
pub fn strip_xssi(body: &str) -> &str {
    let t = body.trim_start();
    match t.strip_prefix(")]}'") {
        Some(rest) => rest.trim_start_matches(['\r', '\n']),
        None => body,
    }
}

pub struct Foyer<'a> {
    client: Client,
    session: &'a mut Session,
    verbose: bool,
}

impl<'a> Foyer<'a> {
    pub fn new(client: Client, session: &'a mut Session, verbose: bool) -> Self {
        Foyer {
            client,
            session,
            verbose,
        }
    }

    pub fn call(&mut self, url: &str, body: &Value) -> Result<Value, CliError> {
        let bearer = self.session.bearer(&self.client)?;
        let (status, text) = self.post(url, body, &bearer)?;
        let (status, text) = if status == 401 || status == 403 {
            if self.verbose {
                eprintln!("foyer: HTTP {status}, minting a fresh bearer and retrying once");
            }
            let bearer = self.session.refresh_bearer(&self.client)?;
            self.post(url, body, &bearer)?
        } else {
            (status, text)
        };
        read_answer(status, &text, url)
    }

    /// [`call`](Self::call) for a command that changes a device, for a caller that must not
    /// send it twice. A connection that never opened sent nothing, a refusal is a refusal, and a
    /// redirect this refused took no command, and all three stay errors. Any other failure may have come after Google took the command, so
    /// it is [`Written::NoAnswer`].
    ///
    /// `in_time` can stop it before each send: nothing goes out once it answers an error.
    pub fn write(
        &mut self,
        url: &str,
        body: &Value,
        in_time: &dyn Fn() -> Result<(), CliError>,
    ) -> Result<Written, CliError> {
        let (client, verbose) = (&self.client, self.verbose);
        let session = &mut *self.session;
        let sent = send_in_time(
            |renew| {
                if renew {
                    session.refresh_bearer(client)
                } else {
                    session.bearer(client)
                }
            },
            in_time,
            |bearer| send_json(client, verbose, url, body, bearer),
        )?;
        let (status, text) = match sent {
            Ok(answer) => answer,
            Err(e) if e.is_connect() => {
                return Err(CliError::Upstream(format!(
                    "foyer request: {}",
                    e.without_url()
                )))
            }
            // Google answered with the redirect and took no command, and this keeps the reason.
            Err(e) if e.is_redirect() => return Err(e.into()),
            Err(e) => return Ok(Written::NoAnswer(e.without_url().to_string())),
        };
        if status >= 500 {
            return Ok(Written::NoAnswer(format!("HTTP {status}")));
        }
        match read_answer(status, &text, url) {
            Ok(_) => Ok(Written::Answered),
            Err(e) if (200..=299).contains(&status) => Ok(Written::NoAnswer(e.to_string())),
            Err(e) => Err(e),
        }
    }

    fn post(&self, url: &str, body: &Value, bearer: &str) -> Result<(u16, String), CliError> {
        self.send(url, body, bearer)
            .map_err(|e| CliError::Upstream(format!("foyer request: {}", e.without_url())))
    }

    fn send(&self, url: &str, body: &Value, bearer: &str) -> Result<(u16, String), reqwest::Error> {
        send_json(&self.client, self.verbose, url, body, bearer)
    }
}

fn send_json(
    client: &Client,
    verbose: bool,
    url: &str,
    body: &Value,
    bearer: &str,
) -> Result<(u16, String), reqwest::Error> {
    if verbose {
        eprintln!("POST {url}");
    }
    let resp = client
        .post(url)
        .bearer_auth(bearer)
        .header(reqwest::header::CONTENT_TYPE, CONTENT_TYPE)
        .header("X-User-Agent", X_USER_AGENT)
        .body(body.to_string())
        .send()?;
    let status = resp.status().as_u16();
    let text = resp.text()?;
    if verbose {
        eprintln!("HTTP {status} ({} bytes)", text.len());
    }
    Ok((status, text))
}

/// A send with the bearer the session has, and once more with a new one if Google refuses that. Getting
/// a bearer can wait on a slow mint, so `in_time` is asked after each one, right
/// before its send.
fn send_in_time<E>(
    mut bearer: impl FnMut(bool) -> Result<String, CliError>,
    in_time: &dyn Fn() -> Result<(), CliError>,
    mut send: impl FnMut(&str) -> Result<(u16, String), E>,
) -> Result<Result<(u16, String), E>, CliError> {
    let first = bearer(false)?;
    in_time()?;
    let sent = send(&first);
    if matches!(sent, Ok((401 | 403, _))) {
        let renewed = bearer(true)?;
        in_time()?;
        return Ok(send(&renewed));
    }
    Ok(sent)
}

/// What a write got back from Google.
#[derive(Debug)]
pub enum Written {
    /// It took the command. The echo does not say the device did (docs/api.md).
    Answered,
    /// The reason, with no URL.
    NoAnswer(String),
}

fn read_answer(status: u16, text: &str, url: &str) -> Result<Value, CliError> {
    match status {
        200..=299 => serde_json::from_str(strip_xssi(text))
            .map_err(|e| CliError::Upstream(format!("foyer returned non-JSON: {e}"))),
        401 | 403 => Err(CliError::Auth(format!(
            "foyer rejected the credential (HTTP {status}); link the Google Home account again"
        ))),
        404 => Err(CliError::NotFound(format!("HTTP 404 from foyer for {url}"))),
        _ => Err(CliError::Upstream(format!(
            "foyer HTTP {status}: {}",
            snippet(text)
        ))),
    }
}

fn snippet(text: &str) -> String {
    let t = text.trim();
    if t.chars().count() > 300 {
        format!("{}…", t.chars().take(300).collect::<String>())
    } else {
        t.to_string()
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;

    /// A server on 127.0.0.1 answering each request with `answer`, and how many arrived.
    pub(crate) fn counting_stub(
        answer: String,
    ) -> (String, std::sync::Arc<std::sync::atomic::AtomicUsize>) {
        use std::io::{Read, Write};
        use std::sync::atomic::Ordering;
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let hits = std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let seen = hits.clone();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let mut stream = stream.unwrap();
                let mut buf = [0u8; 8192];
                let _ = stream.read(&mut buf);
                seen.fetch_add(1, Ordering::SeqCst);
                let _ = stream.write_all(answer.as_bytes());
            }
        });
        (url, hits)
    }

    /// The stubs close after each answer, so the client must not keep a connection for the next
    /// hop, which on one host it otherwise would.
    fn redirect_to(place: &str) -> String {
        format!(
            "HTTP/1.1 307 Temporary Redirect\r\nLocation: {place}\r\nConnection: close\r\n\
             Content-Length: 0\r\n\r\n"
        )
    }

    /// `write` with a bearer that needs no mint.
    fn write_to(url: &str) -> Result<Written, CliError> {
        let mut session = crate::session::Session::with_bearer("user@example.com", "0", "dummy");
        let client = client_builder().build().unwrap();
        Foyer::new(client, &mut session, false).write(url, &serde_json::json!([]), &|| Ok(()))
    }

    /// Google answered with the redirect and took no command, so this is not "may have worked".
    #[test]
    fn a_write_refused_a_redirect_off_its_host_is_a_failure() {
        use std::sync::atomic::Ordering;
        let (elsewhere, arrived) = counting_stub(
            "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\n[]".into(),
        );
        let (first, _) = counting_stub(redirect_to(&format!("{elsewhere}/x")));
        let text = write_to(&first).unwrap_err().to_string();
        assert!(text.contains("another host"), "{text}");
        assert_eq!(arrived.load(Ordering::SeqCst), 0);
    }

    /// The policy refuses a hop off the host, not every hop.
    #[test]
    fn a_write_follows_a_redirect_on_its_own_host() {
        use std::io::{Read, Write};
        use std::sync::atomic::{AtomicUsize, Ordering};
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}/first", listener.local_addr().unwrap());
        let finals = std::sync::Arc::new(AtomicUsize::new(0));
        let reached = finals.clone();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let mut stream = stream.unwrap();
                let mut buf = [0u8; 8192];
                let n = stream.read(&mut buf).unwrap_or(0);
                let answer = if buf[..n].starts_with(b"POST /first") {
                    redirect_to("/second")
                } else {
                    reached.fetch_add(1, Ordering::SeqCst);
                    "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\n[]"
                        .to_string()
                };
                let _ = stream.write_all(answer.as_bytes());
            }
        });
        assert!(matches!(write_to(&url), Ok(Written::Answered)));
        assert_eq!(finals.load(Ordering::SeqCst), 1);
    }

    /// A 307 re-sends the body, and a form to Google's auth endpoint holds a master token.
    #[test]
    fn a_credential_in_a_body_does_not_follow_a_redirect_to_another_host() {
        use std::sync::atomic::Ordering;
        let (elsewhere, arrived) =
            counting_stub("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n".into());
        let (first, _) = counting_stub(format!(
            "HTTP/1.1 307 Temporary Redirect\r\nLocation: {elsewhere}/x\r\nContent-Length: 0\r\n\r\n"
        ));
        let sent = client_builder()
            .build()
            .unwrap()
            .post(&first)
            .form(&[("Token", "dummy")])
            .send();
        let text = CliError::from(sent.unwrap_err()).to_string();
        assert!(text.contains("another host"), "{text}");
        assert_eq!(arrived.load(Ordering::SeqCst), 0);
    }
    use std::cell::{Cell, RefCell};

    /// `send_in_time` with a bearer that needs no mint. What the sends got, for each answer.
    fn sends(answers: &[u16], in_time: &dyn Fn() -> Result<(), CliError>) -> (Vec<String>, bool) {
        let seen = RefCell::new(Vec::new());
        let got = send_in_time(
            |renew| Ok(if renew { "renewed" } else { "cached" }.to_string()),
            in_time,
            |bearer| {
                let mut seen = seen.borrow_mut();
                seen.push(bearer.to_string());
                Ok::<_, CliError>((answers[seen.len() - 1], String::new()))
            },
        );
        (seen.into_inner(), got.is_ok())
    }

    #[test]
    fn a_refused_bearer_gets_one_more_send_with_a_new_one() {
        let (seen, ok) = sends(&[401, 200], &|| Ok(()));
        assert_eq!(seen, ["cached", "renewed"]);
        assert!(ok);
        let (seen, ok) = sends(&[200], &|| Ok(()));
        assert_eq!(seen, ["cached"]);
        assert!(ok);
    }

    #[test]
    fn nothing_goes_out_once_the_time_is_up() {
        let late = || Err(CliError::Upstream("late".into()));
        let (seen, ok) = sends(&[200], &late);
        assert!(seen.is_empty(), "{seen:?}");
        assert!(!ok);
    }

    /// The mint after a refusal can be slow, and the first send was refused, so
    /// nothing has taken effect.
    #[test]
    fn a_mint_that_outlasts_the_time_sends_nothing_more() {
        let asked = Cell::new(0);
        let second_is_late = || {
            asked.set(asked.get() + 1);
            if asked.get() > 1 {
                Err(CliError::Upstream("late".into()))
            } else {
                Ok(())
            }
        };
        let (seen, ok) = sends(&[401, 200], &second_is_late);
        assert_eq!(seen, ["cached"]);
        assert!(!ok);
    }

    #[test]
    fn xssi_prefix_is_stripped() {
        assert_eq!(strip_xssi(")]}'\n[1,2]"), "[1,2]");
        assert_eq!(strip_xssi("[1,2]"), "[1,2]");
    }
}
