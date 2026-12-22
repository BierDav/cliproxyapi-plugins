//! Managed device: a Matrix session this deployment owns for one account.
//!
//! Normally matrix-mcp drives each account with the bearer the MCP client
//! presents, so the Matrix device, and the crypto store holding its keys,
//! belong to that client's login. Lose the store and the device is stranded:
//! the client has to log in again with a new device and somebody has to paste
//! the recovery key into `/setup`.
//!
//! With a managed device the store is disposable instead. Whoever starts the
//! process (in Kubernetes an init container holding a MAS admin client) mints
//! a MAS personal session with a fresh device for the account and writes it
//! to `MATRIX_MCP_MANAGED_SESSION_FILE`:
//!
//! ```json
//! {"user_id": "@owner:example.com", "device_id": "MATRIXMCP-ABCD2345", "access_token": "mpt_..."}
//! ```
//!
//! For that account every MCP request still has to carry a bearer MAS reports
//! as active (it is how the request is authenticated), but matrix-mcp talks to
//! the homeserver as the managed device, never with the bearer. On start it
//! builds the client, waits until the homeserver announces the new device's
//! keys, and, when `MATRIX_MCP_RECOVERY_KEY_FILE` holds the account's Secret
//! Storage recovery key, imports the cross-signing keys and the key backup key
//! with it, exactly as `/setup` would. The device is then cross-signed and
//! decrypts history from key backup, with no human involved.
//!
//! Every new store therefore means a new device. Revoking the previous
//! personal sessions is the starter's job, and it doubles as fencing: a
//! revoked session's token stops working at once, so an old process that is
//! still running somewhere can no longer act as the account.

use std::path::Path;

use anyhow::{Context, Result, bail};
use serde::Deserialize;

/// Path of the JSON session file written by whoever starts the process.
pub const ENV_MANAGED_SESSION_FILE: &str = "MATRIX_MCP_MANAGED_SESSION_FILE";
/// Path of a file holding the managed account's Secret Storage recovery key.
pub const ENV_RECOVERY_KEY_FILE: &str = "MATRIX_MCP_RECOVERY_KEY_FILE";

#[derive(Deserialize)]
struct SessionFile {
    user_id: String,
    device_id: String,
    access_token: String,
}

/// The managed account, its device and the secrets to drive it.
pub struct ManagedDevice {
    pub user_id: String,
    pub device_id: String,
    pub access_token: String,
    pub recovery_key: Option<String>,
}

impl std::fmt::Debug for ManagedDevice {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ManagedDevice")
            .field("user_id", &self.user_id)
            .field("device_id", &self.device_id)
            .field("access_token", &"<redacted>")
            .field(
                "recovery_key",
                &self.recovery_key.as_ref().map(|_| "<redacted>"),
            )
            .finish()
    }
}

impl ManagedDevice {
    /// Read the managed device from the environment, if one is configured.
    ///
    /// A configured but unreadable or malformed file is an error rather than
    /// a silent fallback to the bearer: falling back would quietly turn the
    /// MCP client's device into a second consumer of the same account.
    pub fn from_env() -> Result<Option<Self>> {
        let Ok(session_path) = std::env::var(ENV_MANAGED_SESSION_FILE) else {
            if std::env::var_os(ENV_RECOVERY_KEY_FILE).is_some() {
                bail!("{ENV_RECOVERY_KEY_FILE} is set but {ENV_MANAGED_SESSION_FILE} is not");
            }
            return Ok(None);
        };
        let recovery_path = std::env::var(ENV_RECOVERY_KEY_FILE).ok();
        Self::load(
            Path::new(&session_path),
            recovery_path.as_deref().map(Path::new),
        )
        .map(Some)
    }

    fn load(session_path: &Path, recovery_path: Option<&Path>) -> Result<Self> {
        let raw = std::fs::read_to_string(session_path)
            .with_context(|| format!("read managed session file {}", session_path.display()))?;
        let file: SessionFile = serde_json::from_str(&raw)
            .with_context(|| format!("parse managed session file {}", session_path.display()))?;
        Self::from_parts(file, recovery_path)
    }

    fn from_parts(file: SessionFile, recovery_path: Option<&Path>) -> Result<Self> {
        matrix_sdk::ruma::UserId::parse(&file.user_id)
            .with_context(|| format!("managed session user_id {:?}", file.user_id))?;
        if !crate::device_identity::validate_device_id(&file.device_id) {
            bail!(
                "managed session device_id {:?} is not a valid device id",
                file.device_id
            );
        }
        if file.access_token.trim().is_empty() {
            bail!("managed session access_token is empty");
        }
        let recovery_key = match recovery_path {
            None => None,
            Some(path) => {
                let key = std::fs::read_to_string(path)
                    .with_context(|| format!("read recovery key file {}", path.display()))?;
                let key = key.trim().to_owned();
                if key.is_empty() {
                    bail!("recovery key file {} is empty", path.display());
                }
                Some(key)
            }
        };
        Ok(Self {
            user_id: file.user_id,
            device_id: file.device_id,
            access_token: file.access_token.trim().to_owned(),
            recovery_key,
        })
    }

    /// Whether `mxid` is the managed account.
    #[must_use]
    pub fn manages(&self, mxid: &str) -> bool {
        self.user_id == mxid
    }
}

#[cfg(test)]
#[allow(clippy::unwrap_used)]
mod tests {
    use super::*;

    fn write(dir: &Path, name: &str, body: &str) -> std::path::PathBuf {
        let path = dir.join(name);
        std::fs::write(&path, body).unwrap();
        path
    }

    #[test]
    fn loads_session_and_trims_recovery_key() {
        let tmp = tempfile::tempdir().unwrap();
        let session = write(
            tmp.path(),
            "session.json",
            r#"{"user_id":"@owner:example.com","device_id":"MATRIXMCP-ABCD2345","access_token":"mpt_x"}"#,
        );
        let key = write(tmp.path(), "key", "EsTc abcd efgh\n");
        let m = ManagedDevice::load(&session, Some(&key)).unwrap();
        assert_eq!(m.user_id, "@owner:example.com");
        assert_eq!(m.device_id, "MATRIXMCP-ABCD2345");
        assert_eq!(m.access_token, "mpt_x");
        assert_eq!(m.recovery_key.as_deref(), Some("EsTc abcd efgh"));
        assert!(m.manages("@owner:example.com"));
        assert!(!m.manages("@other:example.com"));
    }

    #[test]
    fn debug_redacts_secrets() {
        let m = ManagedDevice {
            user_id: "@owner:example.com".into(),
            device_id: "DEV".into(),
            access_token: "mpt_secret".into(),
            recovery_key: Some("EsTc secret".into()),
        };
        let shown = format!("{m:?}");
        assert!(!shown.contains("mpt_secret"));
        assert!(!shown.contains("EsTc secret"));
    }

    #[test]
    fn rejects_bad_device_id_and_empty_key() {
        let tmp = tempfile::tempdir().unwrap();
        let bad = write(
            tmp.path(),
            "bad.json",
            r#"{"user_id":"@owner:example.com","device_id":"has spaces","access_token":"t"}"#,
        );
        assert!(ManagedDevice::load(&bad, None).is_err());
        let good = write(
            tmp.path(),
            "good.json",
            r#"{"user_id":"@owner:example.com","device_id":"DEV","access_token":"t"}"#,
        );
        let empty = write(tmp.path(), "empty", "  \n");
        assert!(ManagedDevice::load(&good, Some(&empty)).is_err());
        assert!(
            ManagedDevice::load(&good, None)
                .unwrap()
                .recovery_key
                .is_none()
        );
    }
}
