package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript runs both halves of the sign-in on one page:
//
//   - Opened from the dashboard (state in the fragment), it takes an optional
//     recovery key and sends the browser to the homeserver's SSO login,
//     which returns here with the state in the query. The key waits in this
//     tab's sessionStorage meanwhile, because the login token that comes
//     back expires within seconds, too soon to ask for the key then.
//   - Back with a login token, it removes the token from the address bar,
//     posts token and key to the host's OAuth callback (which accepts them
//     only for this pending sign-in) and shows the progress. Neither ever
//     goes into a URL.
const pageScript = `
const main = document.getElementById("main");
const form = document.getElementById("form");
const result = document.getElementById("result");
const query = new URLSearchParams(location.search);
const fragment = new URLSearchParams(location.hash.slice(1));
const state = query.get("state") || fragment.get("state") || "";
const loginToken = query.get("loginToken") || "";
const keyName = "mcp-matrix-recovery-" + state;
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
function takeKey() {
  try {
    const key = sessionStorage.getItem(keyName) || "";
    sessionStorage.removeItem(keyName);
    return key;
  } catch (error) {
    return "";
  }
}
async function watch() {
  for (let i = 0; i < 600; i++) {
    const response = await fetch(location.pathname + "/status?state=" + state, {credentials: "omit", cache: "no-store"});
    if (!response.ok) { show("The sign-in expired before it finished; start it again from the dashboard.", false); return; }
    const status = await response.json();
    if (status.user_id) {
      const who = "Linked " + status.user_id + " on device " + status.device_id + ". ";
      if (status.setup === "done") { show(who + (status.message || "You can close this tab."), true); return; }
      if (status.setup === "failed") { show(who + "Setting up the device failed: " + status.message, false); return; }
      show(who + (status.setup === "recovering" ? "Unlocking encrypted rooms with the recovery key…" : "Starting the device…"), true);
    } else {
      show("Linking the account…", true);
    }
    await new Promise((resolve) => setTimeout(resolve, 2000));
  }
}
async function finish() {
  history.replaceState(null, "", location.pathname);
  form.hidden = true;
  const key = takeKey();
  show("Sending the login to the gateway…", true);
  try {
    const response = await fetch("/v0/management/oauth-callback", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      credentials: "omit",
      body: JSON.stringify({provider: main.dataset.provider, state, code: JSON.stringify({login_token: loginToken, recovery_key: key})}),
    });
    const answer = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(answer.error || "the gateway answered " + response.status);
    await watch();
  } catch (error) {
    show("Not linked: " + error.message, false);
  }
}
if (!/^[0-9a-f]{32}$/.test(state)) {
  form.hidden = true;
  takeKey();
  show("Start this from the dashboard: add a Matrix (mcp-matrix) credential there and open the link it shows.", false);
} else if (loginToken) {
  finish();
} else {
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    const key = form.recovery.value.trim();
    try {
      if (key) sessionStorage.setItem(keyName, key); else sessionStorage.removeItem(keyName);
    } catch (error) {
      if (key) { show("This browser keeps no session storage; sign in without the key, then sign in again with it.", false); return; }
    }
    form.recovery.value = "";
    const back = location.origin + location.pathname + "?state=" + state;
    location.assign(main.dataset.homeserver + "/_matrix/client/v3/login/sso/redirect?redirectUrl=" + encodeURIComponent(back));
  });
}
`

var pageTemplate = template.Must(template.New("connect").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Link a Matrix account</title>
<style>
:root { color-scheme: light dark; --fg: #17191c; --muted: #5c6470; --bg: #fff; --card: #f4f6f8; --line: #d5dbe1; --accent: #0b8a64; --error: #d1242f; }
@media (prefers-color-scheme: dark) { :root { --fg: #ebeef2; --muted: #9aa3ad; --bg: #111417; --card: #1a1e23; --line: #353c44; --accent: #1fbf8f; --error: #f85149; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
p { margin: 0 0 12px; color: var(--muted); }
label { display: block; font-weight: 600; margin-top: 16px; }
button { display: inline-block; border: 0; border-radius: 6px; padding: 8px 14px; margin-top: 12px; font: inherit; font-weight: 600; cursor: pointer; color: #fff; background: var(--accent); }
input { width: 100%; padding: 8px 10px; margin: 8px 0 4px; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: 14px ui-monospace, SFMono-Regular, Menlo, monospace; }
code { background: var(--card); border: 1px solid var(--line); border-radius: 4px; padding: 0 4px; word-break: break-all; }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--accent); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main id="main" data-provider="{{.Provider}}" data-homeserver="{{.Homeserver}}">
<h1>Link a Matrix account</h1>
<p>You sign in at <code>{{.Homeserver}}</code>; the gateway then acts as that account with a device of its own, so agents can read and send messages, including in encrypted rooms.</p>
<form id="form" autocomplete="off">
<label for="recovery">Recovery key (optional)</label>
<input id="recovery" name="recovery" type="password" placeholder="EsT… (Secret Storage recovery key or passphrase)" spellcheck="false">
<p>Needed once per device to read encrypted rooms: it cross-signs the gateway's device and restores room keys from key backup. It is used once and not stored. Without it, sign in again later with the key.</p>
<button name="submit" type="submit">Sign in with Matrix</button>
</form>
<div id="result" role="status"></div>
</main>
<script>{{.Script}}</script>
</body>
</html>
`))

// connectPage renders the sign-in page and returns it with its script.
func connectPage(cfg pluginConfig) ([]byte, string) {
	var out bytes.Buffer
	_ = pageTemplate.Execute(&out, map[string]any{"Provider": providerKey, "Homeserver": cfg.Homeserver, "Script": template.JS(pageScript)})
	return out.Bytes(), pageScript
}

// pageHeaders allow only this page's own script and requests to its origin.
func pageHeaders(script string) http.Header {
	sum := sha256.Sum256([]byte(script))
	return http.Header{
		"Content-Type": {"text/html; charset=utf-8"},
		"Content-Security-Policy": {"default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"},
		"Cache-Control":          {"no-store"},
		"Referrer-Policy":        {"no-referrer"},
		"X-Content-Type-Options": {"nosniff"},
	}
}
