//! One matrix-mcp service per linked account, driven in process.
//!
//! matrix-mcp serves `MatrixMcpService` over Streamable HTTP, and its HTTP
//! layer hands each request's authenticated identity and bearer to the tools
//! as `http::request::Parts` extensions. Here the service runs over an
//! in-memory rmcp transport instead, and every request carries the linked
//! account the same way, so the tools run unchanged.
//!
//! The functions here block; they are called from Go threads through
//! [`crate::ffi`], never from inside the runtime.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicI64, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, Once, OnceLock, Weak};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, anyhow, bail};
use futures::StreamExt as _;
use futures::channel::mpsc;
use matrix_sdk::ruma::api::client::keys::get_keys;
use matrix_sdk::ruma::{OwnedDeviceId, OwnedUserId};
use rmcp::model::{ClientJsonRpcMessage, GetExtensions as _, JsonRpcMessage, NumberOrString};
use rmcp::model::{ErrorData, ServerJsonRpcMessage};
use rmcp::service::{RoleServer, RunningService};
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest as _, Sha256};
use tokio::runtime::Runtime;
use tokio::sync::oneshot;
use tracing::{info, warn};

use crate::auth::AccessToken;
use crate::config::{StoreConfig, TtsConfig};
use crate::key_backup_gate::KeyBackupGate;
use crate::mas::{AuthenticatedIdentity, MasIntrospectionClient};
use crate::matrix_client::MatrixClientCache;
use crate::mcp::{Deployment, MatrixMcpService};
use crate::rate_limit::Limiter;

/// A linked Matrix login (credential type `mcp-matrix`).
#[derive(Debug, Clone, Deserialize, PartialEq, Eq)]
pub struct Account {
    pub user_id: String,
    pub device_id: String,
    pub access_token: String,
    /// Client-server API base URL matrix-sdk talks to: the plugin's sync
    /// relay in front of the homeserver.
    pub homeserver_url: String,
}

/// Plugin configuration that shapes the service.
#[derive(Debug, Clone, Deserialize, PartialEq, Eq)]
pub struct Settings {
    /// Directory for the encrypted matrix-sdk stores; must survive restarts.
    pub state_dir: String,
    /// Secret the store passphrases are derived from (matrix-mcp's
    /// `MATRIX_MCP_STORE_PEPPER`).
    pub store_pepper: String,
    /// Where the user unlocks encrypted rooms; tools name it in hints.
    #[serde(default)]
    pub setup_url: String,
    pub rate_limit_reads_per_min: u32,
    pub rate_limit_writes_per_min: u32,
    pub download_max_bytes: u64,
    pub upload_max_bytes: usize,
    #[serde(default)]
    pub tts_base_url: String,
    #[serde(default)]
    pub tts_bearer_token: String,
}

/// Same as matrix-mcp's `/setup`: at most this many encrypted rooms have
/// their keys pulled from key backup after a recovery, each bounded in time.
const KEY_BACKUP_MAX_ROOMS: usize = 200;
const KEY_BACKUP_ROOM_TIMEOUT: Duration = Duration::from_secs(15);
/// How long a recovery waits for the homeserver to list the device's keys
/// (matrix-mcp waits as long for its managed device).
const PUBLISH_CEILING: Duration = Duration::from_mins(10);

static RUNTIME: Mutex<Option<Arc<Runtime>>> = Mutex::new(None);
static INSTANCES: Mutex<Option<HashMap<String, Arc<Instance>>>> = Mutex::new(None);
static TOOLS: OnceLock<Value> = OnceLock::new();

/// Panics seen in this process, and the waiting requests of every session.
///
/// rmcp runs each request in a task of its own and sends no answer when the
/// task panics, so the caller would wait forever. A panic therefore fails
/// every request in flight, and the instances started before it are
/// restarted on their next use, as their state may be broken.
static PANICS: AtomicU64 = AtomicU64::new(0);
static ALL_PENDING: Mutex<Vec<Weak<Mutex<PendingMap>>>> = Mutex::new(Vec::new());
static PANIC_HOOK: Once = Once::new();

fn install_panic_hook() {
    PANIC_HOOK.call_once(|| {
        let previous = std::panic::take_hook();
        std::panic::set_hook(Box::new(move |info| {
            previous(info);
            PANICS.fetch_add(1, Ordering::SeqCst);
            // try_lock: the panic may have struck while a lock was held.
            if let Ok(mut all) = ALL_PENDING.try_lock() {
                all.retain(|weak| match weak.upgrade() {
                    Some(pending) => {
                        if let Ok(mut map) = pending.try_lock() {
                            // Dropping the senders fails their receivers.
                            map.clear();
                        }
                        true
                    }
                    None => false,
                });
            }
        }));
    });
}

fn runtime() -> Result<Arc<Runtime>> {
    let mut guard = RUNTIME
        .lock()
        .map_err(|_| anyhow!("runtime lock poisoned"))?;
    if let Some(rt) = guard.as_ref() {
        return Ok(Arc::clone(rt));
    }
    let rt = Arc::new(
        tokio::runtime::Builder::new_multi_thread()
            .thread_name("cliproxyapi-matrix")
            .enable_all()
            .build()
            .context("start the tokio runtime")?,
    );
    *guard = Some(Arc::clone(&rt));
    Ok(rt)
}

fn block_on<F: Future>(fut: F) -> Result<F::Output> {
    Ok(runtime()?.block_on(fut))
}

/// Install a stderr logger for matrix-mcp's tracing output. Later calls
/// keep the first filter.
pub fn init_logging(filter: &str) {
    let filter = tracing_subscriber::EnvFilter::try_new(filter)
        .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("warn"));
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_writer(std::io::stderr)
        .with_ansi(false)
        .try_init();
}

/// An error matrix-mcp answered a request with.
#[derive(Debug, thiserror::Error)]
#[error("{0}")]
pub struct RpcError(pub ErrorData);

type PendingMap = HashMap<i64, oneshot::Sender<ServerJsonRpcMessage>>;
type Pending = Arc<Mutex<PendingMap>>;

/// A `MatrixMcpService` served over an in-memory transport.
struct Session {
    tx: mpsc::UnboundedSender<ClientJsonRpcMessage>,
    pending: Pending,
    next_id: AtomicI64,
    running: Mutex<Option<RunningService<RoleServer, MatrixMcpService>>>,
}

impl Session {
    async fn start(service: MatrixMcpService) -> Result<Self> {
        let (client_tx, server_rx) = mpsc::unbounded::<ClientJsonRpcMessage>();
        let (server_tx, mut client_rx) = mpsc::unbounded::<ServerJsonRpcMessage>();
        install_panic_hook();
        let pending: Pending = Arc::new(Mutex::new(HashMap::new()));
        if let Ok(mut all) = ALL_PENDING.lock() {
            all.retain(|weak| weak.strong_count() > 0);
            all.push(Arc::downgrade(&pending));
        }
        let reader_pending = Arc::clone(&pending);
        let reply_tx = client_tx.clone();
        tokio::spawn(async move {
            while let Some(message) = client_rx.next().await {
                match message {
                    JsonRpcMessage::Response(response) => {
                        let id = response.id.clone();
                        deliver(&reader_pending, &id, JsonRpcMessage::Response(response));
                    }
                    JsonRpcMessage::Error(error) => {
                        if let Some(id) = error.id.clone() {
                            deliver(&reader_pending, &id, JsonRpcMessage::Error(error));
                        }
                    }
                    // The full surface never asks the client anything; refuse
                    // so a request cannot hang the server.
                    JsonRpcMessage::Request(request) => {
                        let refusal = serde_json::from_value::<ClientJsonRpcMessage>(json!({
                            "jsonrpc": "2.0",
                            "id": request.id,
                            "error": {"code": -32601, "message": "not supported in process"},
                        }));
                        if let Ok(refusal) = refusal {
                            let _ = reply_tx.unbounded_send(refusal);
                        }
                    }
                    JsonRpcMessage::Notification(_) => {}
                }
            }
            // The server is gone: fail what still waits.
            if let Ok(mut map) = reader_pending.lock() {
                map.clear();
            }
        });
        let serving = tokio::spawn(rmcp::serve_server(service, (server_tx, server_rx)));
        let session = Self {
            tx: client_tx,
            pending,
            next_id: AtomicI64::new(1),
            running: Mutex::new(None),
        };
        session
            .request(
                "initialize",
                json!({
                    "protocolVersion": "2025-06-18",
                    "capabilities": {},
                    "clientInfo": {"name": "cliproxyapi-matrix", "version": env!("CARGO_PKG_VERSION")},
                }),
                None,
            )
            .await
            .context("initialize matrix-mcp")?;
        session.notify("notifications/initialized")?;
        let running = serving
            .await
            .context("matrix-mcp task")?
            .map_err(|e| anyhow!("matrix-mcp did not start: {e}"))?;
        *session
            .running
            .lock()
            .map_err(|_| anyhow!("lock poisoned"))? = Some(running);
        Ok(session)
    }

    fn notify(&self, method: &str) -> Result<()> {
        let message: ClientJsonRpcMessage =
            serde_json::from_value(json!({"jsonrpc": "2.0", "method": method}))?;
        self.tx
            .unbounded_send(message)
            .map_err(|_| anyhow!("matrix-mcp stopped"))
    }

    /// Send one request, with `parts` as the request's HTTP parts, and
    /// return its result.
    async fn request(
        &self,
        method: &str,
        params: Value,
        parts: Option<http::request::Parts>,
    ) -> Result<Value> {
        let id = self.next_id.fetch_add(1, Ordering::Relaxed);
        let mut message: ClientJsonRpcMessage = serde_json::from_value(
            json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params}),
        )
        .with_context(|| format!("invalid {method} request"))?;
        if let (JsonRpcMessage::Request(request), Some(parts)) = (&mut message, parts) {
            request.request.extensions_mut().insert(parts);
        }
        let (done, wait) = oneshot::channel();
        self.pending
            .lock()
            .map_err(|_| anyhow!("lock poisoned"))?
            .insert(id, done);
        if self.tx.unbounded_send(message).is_err() {
            self.forget(id);
            bail!("matrix-mcp stopped");
        }
        match wait.await {
            Ok(JsonRpcMessage::Response(response)) => Ok(serde_json::to_value(&response.result)?),
            Ok(JsonRpcMessage::Error(error)) => Err(RpcError(error.error).into()),
            Ok(_) => bail!("unexpected answer from matrix-mcp"),
            Err(_) => {
                bail!("the Matrix library failed while serving this call (see the log); try again")
            }
        }
    }

    fn forget(&self, id: i64) {
        if let Ok(mut map) = self.pending.lock() {
            map.remove(&id);
        }
    }

    async fn stop(&self) {
        let running = self.running.lock().ok().and_then(|mut r| r.take());
        if let Some(running) = running {
            let _ = running.cancel().await;
        }
    }
}

fn deliver(pending: &Pending, id: &NumberOrString, message: ServerJsonRpcMessage) {
    let NumberOrString::Number(id) = id else {
        return;
    };
    let waiter = pending.lock().ok().and_then(|mut map| map.remove(id));
    if let Some(waiter) = waiter {
        let _ = waiter.send(message);
    }
}

/// The service, client cache and identity of one account.
struct Instance {
    account: Account,
    settings: Settings,
    identity: AuthenticatedIdentity,
    clients: MatrixClientCache,
    gate: KeyBackupGate,
    session: Session,
    /// [`PANICS`] when the instance started.
    panics: u64,
}

/// The Matrix server name of a user id (`@alice:example.org` → `example.org`).
fn server_name(user_id: &str) -> &str {
    user_id.split_once(':').map_or("", |(_, server)| server)
}

fn build_service(
    homeserver_url: &str,
    settings: &Settings,
    server_name: &str,
) -> Result<(MatrixMcpService, MatrixClientCache, KeyBackupGate)> {
    let store = StoreConfig {
        root: store_root(settings),
        pepper: settings.store_pepper.clone(),
    };
    let clients = MatrixClientCache::new(homeserver_url.to_owned(), store);
    // Never asked: the gateway authenticates callers. matrix-mcp only drops
    // tokens from its cache after a homeserver 401.
    let mas = MasIntrospectionClient::new(
        "http://127.0.0.1:9",
        "cliproxyapi-matrix".to_owned(),
        String::new(),
        String::new(),
        server_name.to_owned(),
    )?;
    let limiter = Limiter::new(
        settings.rate_limit_reads_per_min,
        settings.rate_limit_writes_per_min,
    )
    .ok_or_else(|| anyhow!("rate limits must be greater than zero"))?;
    let tts =
        (!settings.tts_base_url.is_empty() && !settings.tts_bearer_token.is_empty()).then(|| {
            Arc::new(TtsConfig {
                base_url: settings.tts_base_url.trim_end_matches('/').to_owned(),
                bearer_token: settings.tts_bearer_token.clone(),
            })
        });
    let gate = KeyBackupGate::new();
    let service = MatrixMcpService::new(
        clients.clone(),
        mas,
        Arc::new(limiter),
        settings.download_max_bytes,
        settings.upload_max_bytes,
        gate.clone(),
        tts,
        Deployment {
            server_name: server_name.to_owned(),
            setup_url: settings.setup_url.clone(),
        },
    );
    Ok((service, clients, gate))
}

fn store_root(settings: &Settings) -> PathBuf {
    Path::new(&settings.state_dir).join("store")
}

/// matrix-mcp's store directory name for a user (`matrix_client.rs`).
fn store_dir_name(user_id: &str) -> String {
    let digest = Sha256::digest(user_id.as_bytes());
    hex::encode(&digest[..16])
}

/// A crypto store belongs to one device. When an account comes back with
/// another device id, keep the old store aside instead of failing to open it
/// or deleting keys that may still be needed.
fn claim_store(settings: &Settings, account: &Account) -> Result<()> {
    let root = store_root(settings);
    std::fs::create_dir_all(&root).with_context(|| format!("create {}", root.display()))?;
    let name = store_dir_name(&account.user_id);
    let marker = root.join(format!("{name}.device"));
    let previous = std::fs::read_to_string(&marker).unwrap_or_default();
    let previous = previous.trim();
    if previous == account.device_id {
        return Ok(());
    }
    let dir = root.join(&name);
    if !previous.is_empty() && dir.exists() {
        let aside = root.join(format!("{name}.device-{previous}"));
        warn!(
            user_id = %account.user_id,
            old_device = previous,
            new_device = %account.device_id,
            "the account has a new device; keeping the old crypto store aside"
        );
        let _ = std::fs::remove_dir_all(&aside);
        std::fs::rename(&dir, &aside).with_context(|| format!("move {}", dir.display()))?;
    }
    std::fs::write(&marker, &account.device_id)
        .with_context(|| format!("write {}", marker.display()))
}

impl Instance {
    async fn start(account: Account, settings: Settings) -> Result<Self> {
        let panics = PANICS.load(Ordering::SeqCst);
        if account.user_id.is_empty()
            || account.device_id.is_empty()
            || account.access_token.is_empty()
        {
            bail!("the Matrix account needs a user id, a device id and an access token");
        }
        if settings.state_dir.is_empty() || settings.store_pepper.len() < 32 {
            bail!("a state directory and a store pepper of 32 or more characters are required");
        }
        claim_store(&settings, &account)?;
        let server = server_name(&account.user_id).to_owned();
        let (service, clients, gate) = build_service(&account.homeserver_url, &settings, &server)?;
        let session = Session::start(service).await?;
        let identity = AuthenticatedIdentity {
            mas_subject: format!("cliproxyapi:{}", account.user_id),
            mxid: account.user_id.clone(),
            device_id: Some(account.device_id.clone()),
            raw_scope: None,
            exp: None,
        };
        info!(user_id = %account.user_id, device_id = %account.device_id, "matrix account started");
        Ok(Self {
            account,
            settings,
            identity,
            clients,
            gate,
            session,
            panics,
        })
    }

    fn parts(&self, access_token: &str) -> http::request::Parts {
        let (mut parts, ()) = http::Request::new(()).into_parts();
        parts.extensions.insert(self.identity.clone());
        parts
            .extensions
            .insert(AccessToken(access_token.to_owned()));
        parts
    }

    async fn stop(&self) {
        self.session.stop().await;
        self.clients.evict(&self.account.user_id).await;
    }
}

impl Instance {
    /// Whether this instance can serve `account` with `settings`.
    ///
    /// A new access token restarts it too: matrix-mcp would swap the token
    /// into the cached client with `restore_session`, which panics in
    /// matrix-sdk 0.17 once a session is set. A new client opens the same
    /// store, so nothing but the in-memory state is lost.
    fn serves(&self, account: &Account, settings: &Settings) -> bool {
        self.account == *account
            && self.settings == *settings
            && self.panics == PANICS.load(Ordering::SeqCst)
    }
}

/// The running instance for `account`, started or restarted as needed.
fn instance(account: &Account, settings: &Settings) -> Result<Arc<Instance>> {
    let mut stale = None;
    {
        let guard = INSTANCES.lock().map_err(|_| anyhow!("lock poisoned"))?;
        if let Some(existing) = guard.as_ref().and_then(|m| m.get(&account.user_id)) {
            if existing.serves(account, settings) {
                return Ok(Arc::clone(existing));
            }
            stale = Some(Arc::clone(existing));
        }
    }
    if let Some(stale) = stale {
        block_on(stale.stop())?;
    }
    let started = Arc::new(block_on(Instance::start(
        account.clone(),
        settings.clone(),
    ))??);
    let mut guard = INSTANCES.lock().map_err(|_| anyhow!("lock poisoned"))?;
    let map = guard.get_or_insert_with(HashMap::new);
    if let Some(raced) = map.get(&account.user_id)
        && raced.serves(account, settings)
    {
        let raced = Arc::clone(raced);
        drop(guard);
        block_on(started.stop())?;
        return Ok(raced);
    }
    map.insert(account.user_id.clone(), Arc::clone(&started));
    Ok(started)
}

/// matrix-mcp's tool list (`tools/list` result). The tools do not depend on
/// an account, so a service without one answers.
pub fn list_tools() -> Result<Value> {
    if let Some(tools) = TOOLS.get() {
        return Ok(tools.clone());
    }
    let settings = Settings {
        state_dir: std::env::temp_dir()
            .join("cliproxyapi-matrix-tools")
            .display()
            .to_string(),
        store_pepper: "0".repeat(64),
        setup_url: String::new(),
        rate_limit_reads_per_min: 1,
        rate_limit_writes_per_min: 1,
        download_max_bytes: 1,
        upload_max_bytes: 1,
        tts_base_url: String::new(),
        tts_bearer_token: String::new(),
    };
    let tools = block_on(async {
        let (service, _, _) = build_service("http://127.0.0.1:9", &settings, "localhost")?;
        let session = Session::start(service).await?;
        let tools = session.request("tools/list", json!({}), None).await;
        session.stop().await;
        tools
    })??;
    Ok(TOOLS.get_or_init(|| tools).clone())
}

/// Call one tool as `account`. matrix-mcp's own errors come back as a tool
/// error result, like the gateway showed them.
pub fn call_tool(
    account: &Account,
    settings: &Settings,
    name: &str,
    arguments: Value,
) -> Result<Value> {
    let instance = instance(account, settings)?;
    let mut params = json!({"name": name});
    if !arguments.is_null() {
        params["arguments"] = arguments;
    }
    let parts = instance.parts(&account.access_token);
    match block_on(instance.session.request("tools/call", params, Some(parts)))? {
        Ok(result) => Ok(result),
        Err(error) => match error.downcast::<RpcError>() {
            Ok(RpcError(data)) => Ok(error_result(&data)),
            Err(other) => Err(other),
        },
    }
}

fn error_result(data: &ErrorData) -> Value {
    let mut text = data.message.to_string();
    if let Some(extra) = &data.data {
        text.push('\n');
        text.push_str(&extra.to_string());
    }
    json!({"content": [{"type": "text", "text": text}], "isError": true})
}

/// Start the account's client (sync and key upload) without calling a tool.
pub fn warm(account: &Account, settings: &Settings) -> Result<()> {
    let instance = instance(account, settings)?;
    block_on(
        instance
            .clients
            .for_user(&instance.identity, &account.access_token),
    )??;
    Ok(())
}

/// Import the cross-signing and key backup keys with the account's recovery
/// key, as matrix-mcp's `/setup` does, then pull room keys from key backup
/// in the background. Waits first until the homeserver lists the device's
/// keys, as matrix-mcp does for its managed device.
pub fn recover(account: &Account, settings: &Settings, recovery_key: &str) -> Result<Value> {
    let key = recovery_key.trim();
    if key.is_empty() {
        bail!("the recovery key is empty");
    }
    let instance = instance(account, settings)?;
    block_on(async move {
        let client = instance
            .clients
            .for_user(&instance.identity, &account.access_token)
            .await?;
        wait_for_device_keys(&client, &account.user_id, &account.device_id).await?;
        client
            .encryption()
            .recovery()
            .recover(key)
            .await
            .map_err(|e| anyhow!("recovery failed: {e}"))?;
        if let Some(me) = client.user_id() {
            let _ = client.encryption().request_user_identity(me).await;
        }
        let cross_signed = client
            .encryption()
            .cross_signing_status()
            .await
            .is_some_and(|s| s.is_complete());
        let key_backup = client.encryption().backups().are_enabled().await;
        info!(user_id = %account.user_id, cross_signed, key_backup, "recovered the device");
        tokio::spawn(download_room_keys(
            Arc::clone(&client),
            instance.gate.clone(),
            instance.identity.mas_subject.clone(),
        ));
        Ok(json!({"cross_signed": cross_signed, "key_backup_enabled": key_backup}))
    })?
}

async fn wait_for_device_keys(
    client: &matrix_sdk::Client,
    user_id: &str,
    device_id: &str,
) -> Result<()> {
    let user: OwnedUserId = user_id.parse().context("invalid user id")?;
    let device: OwnedDeviceId = device_id.into();
    let started = Instant::now();
    loop {
        let mut request = get_keys::v3::Request::new();
        request
            .device_keys
            .insert(user.clone(), vec![device.clone()]);
        match client.send(request).await {
            Ok(response)
                if response
                    .device_keys
                    .get(&user)
                    .is_some_and(|devices| devices.contains_key(&device)) =>
            {
                return Ok(());
            }
            Ok(_) => {}
            Err(e) => warn!(user_id, error = %e, "keys query failed while waiting for the device"),
        }
        if started.elapsed() >= PUBLISH_CEILING {
            bail!(
                "the homeserver does not list this device's keys yet; try again in a few minutes"
            );
        }
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

/// matrix-mcp's `/setup` history download: room keys of up to
/// [`KEY_BACKUP_MAX_ROOMS`] encrypted rooms, through the shared gate.
async fn download_room_keys(client: Arc<matrix_sdk::Client>, gate: KeyBackupGate, caller: String) {
    let rooms: Vec<_> = client
        .joined_rooms()
        .into_iter()
        .filter(|room| room.encryption_state().is_encrypted())
        .take(KEY_BACKUP_MAX_ROOMS)
        .collect();
    let (mut succeeded, mut failed) = (0usize, 0usize);
    for room in &rooms {
        let room_id = room.room_id().to_owned();
        let Ok(Some(permit)) = gate.try_acquire(&caller, &room_id) else {
            continue;
        };
        let pulled = tokio::time::timeout(
            KEY_BACKUP_ROOM_TIMEOUT,
            client
                .encryption()
                .backups()
                .download_room_keys_for_room(&room_id),
        )
        .await;
        if matches!(pulled, Ok(Ok(()))) {
            succeeded += 1;
            permit.record_success();
        } else {
            failed += 1;
        }
    }
    info!(
        rooms = rooms.len(),
        succeeded, failed, "key backup history download complete"
    );
}

/// Stop one account's instance.
pub fn stop(user_id: &str) -> Result<()> {
    let removed = INSTANCES
        .lock()
        .map_err(|_| anyhow!("lock poisoned"))?
        .as_mut()
        .and_then(|m| m.remove(user_id));
    if let Some(instance) = removed {
        block_on(instance.stop())?;
    }
    Ok(())
}

/// Stop every instance and the runtime.
pub fn shutdown() {
    let instances: Vec<_> = INSTANCES
        .lock()
        .ok()
        .and_then(|mut m| m.take())
        .map(|m| m.into_values().collect())
        .unwrap_or_default();
    if let Ok(rt) = runtime() {
        rt.block_on(async {
            for instance in &instances {
                instance.stop().await;
            }
        });
    }
    drop(instances);
    let rt = RUNTIME.lock().ok().and_then(|mut r| r.take());
    if let Some(rt) = rt
        && let Ok(rt) = Arc::try_unwrap(rt)
    {
        rt.shutdown_timeout(Duration::from_secs(5));
    }
}
