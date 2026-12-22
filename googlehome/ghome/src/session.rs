//! Credential state of one call: the account's master token, the Android id it was minted for,
//! and the short-lived bearer minted from it.
//!
//! Changed from google-home-cli: the credential comes with each call (the plugin reads it from
//! the host's `mcp-googlehome` credential), never from a keychain, and the bearer is cached in
//! this process only, by master token, as the gateway patch did for `GHOME_MASTER_TOKEN`.

use std::collections::HashMap;
use std::sync::Mutex;

use pk_cli_core::CliError;
use reqwest::blocking::Client;

use crate::gpsoauth;

/// Treat a bearer expiring within this window as already gone, so a command
/// doesn't start work that 401s partway through.
const SKEW_SECS: u64 = 60;
/// Google usually reports `Expiry`; when it doesn't, assume the documented
/// one-hour lifetime minus a margin.
const FALLBACK_TTL_SECS: u64 = 55 * 60;

#[derive(Debug, Clone)]
struct CachedBearer {
    token: String,
    expires_at: u64,
}

/// The bearers minted in this process, by the master token they came from, so the next call
/// skips the mint.
static BEARERS: Mutex<Option<HashMap<String, CachedBearer>>> = Mutex::new(None);

fn cached(master: &str) -> Option<CachedBearer> {
    BEARERS.lock().ok()?.as_ref()?.get(master).cloned()
}

fn keep(master: &str, bearer: &CachedBearer) {
    if let Ok(mut kept) = BEARERS.lock() {
        let kept = kept.get_or_insert_with(HashMap::new);
        // Expired bearers of removed accounts go, so the map stays small.
        let now = now_unix();
        kept.retain(|_, b| b.expires_at > now);
        kept.insert(master.to_string(), bearer.clone());
    }
}

fn forget(master: &str) {
    if let Ok(mut kept) = BEARERS.lock() {
        if let Some(kept) = kept.as_mut() {
            kept.remove(master);
        }
    }
}

pub fn now_unix() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

pub struct Session {
    pub email: String,
    pub android_id: String,
    master: String,
    bearer: Option<CachedBearer>,
    /// [`gpsoauth::AUTH_URL`], or a stub's in a test.
    auth_url: String,
}

impl Session {
    /// The session of a linked account, with the bearer this process last minted for it.
    /// `auth_url` replaces Google's auth endpoint in tests.
    pub fn new(email: &str, android_id: &str, master: &str, auth_url: Option<&str>) -> Self {
        Session {
            email: email.to_string(),
            android_id: android_id.to_string(),
            master: master.to_string(),
            bearer: cached(master),
            auth_url: auth_url.unwrap_or(gpsoauth::AUTH_URL).to_string(),
        }
    }

    pub fn bearer_is_valid(&self) -> bool {
        matches!(&self.bearer, Some(b) if now_unix() + SKEW_SECS < b.expires_at)
    }

    /// A usable bearer: the cached one while it lasts, else a freshly minted one.
    pub fn bearer(&mut self, client: &Client) -> Result<String, CliError> {
        if self.bearer_is_valid() {
            if let Some(b) = &self.bearer {
                return Ok(b.token.clone());
            }
        }
        self.mint(client)
    }

    /// Drop the cached bearer (after a 401/403) and mint a new one.
    pub fn refresh_bearer(&mut self, client: &Client) -> Result<String, CliError> {
        self.bearer = None;
        forget(&self.master);
        self.mint(client)
    }

    fn mint(&mut self, client: &Client) -> Result<String, CliError> {
        let now = now_unix();
        let minted = gpsoauth::get_auth_token(
            client,
            &self.auth_url,
            &self.master,
            &self.android_id,
            gpsoauth::HOMEGRAPH_SCOPE,
            &self.email,
        )?;
        let cap = now + FALLBACK_TTL_SECS;
        let expires_at = match minted.expiry {
            Some(e) if e > now => e.min(cap),
            _ => cap,
        };
        let bearer = CachedBearer {
            token: minted.auth.clone(),
            expires_at,
        };
        keep(&self.master, &bearer);
        self.bearer = Some(bearer);
        Ok(minted.auth)
    }

    /// A session holding a bearer that is good for an hour, so a test mints nothing.
    #[cfg(test)]
    pub fn with_bearer(email: &str, android_id: &str, token: &str) -> Self {
        let mut session = Self::new(
            email,
            android_id,
            "dummy-master",
            Some("http://127.0.0.1:9/"),
        );
        session.bearer = Some(CachedBearer {
            token: token.to_string(),
            expires_at: now_unix() + 3600,
        });
        session
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_minted_bearer_is_kept_for_its_master_token_only() {
        keep(
            "dummy-master-a",
            &CachedBearer {
                token: "dummy-bearer-a".into(),
                expires_at: now_unix() + 3600,
            },
        );
        let a = Session::new(
            "a@example.com",
            "0",
            "dummy-master-a",
            Some("http://127.0.0.1:9/"),
        );
        assert!(a.bearer_is_valid());
        let b = Session::new(
            "b@example.com",
            "0",
            "dummy-master-b",
            Some("http://127.0.0.1:9/"),
        );
        assert!(!b.bearer_is_valid());
        forget("dummy-master-a");
        let a = Session::new(
            "a@example.com",
            "0",
            "dummy-master-a",
            Some("http://127.0.0.1:9/"),
        );
        assert!(!a.bearer_is_valid());
    }
}
