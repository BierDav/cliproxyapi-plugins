package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript reads the sign-in state from the fragment and sends the account
// and token to the host's OAuth callback, which accepts them only for a
// pending sign-in of this provider. It never puts the token in a URL.
const pageScript = `
const form = document.getElementById("form");
const result = document.getElementById("result");
const androidRow = document.getElementById("android-row");
const state = new URLSearchParams(location.hash.slice(1)).get("state") || "";
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
function isMaster() {
  return form.token.value.trim().startsWith("aas_et/");
}
form.token.addEventListener("input", () => {
  androidRow.hidden = !isMaster();
  form.android_id.required = isMaster();
});
if (!/^[0-9a-f]{32}$/.test(state)) {
  form.hidden = true;
  show("Start this from the dashboard: add a Google Home account there and open the link it shows.", false);
}
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const email = form.email.value.trim();
  const token = form.token.value.trim();
  if (!email || !token) return;
  const code = {email, token};
  if (isMaster()) code.android_id = form.android_id.value.trim();
  form.submit.disabled = true;
  show("Sending…", true);
  try {
    const response = await fetch("/v0/management/oauth-callback", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      credentials: "omit",
      body: JSON.stringify({provider: form.dataset.provider, state, code: JSON.stringify(code)}),
    });
    const answer = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(answer.error || "the gateway answered " + response.status);
    form.token.value = "";
    form.android_id.value = "";
    form.hidden = true;
    show("Sent. The dashboard now checks the token with Google and adds the account; you can close this tab.", true);
  } catch (error) {
    form.submit.disabled = false;
    show("Not sent: " + error.message, false);
  }
});
`

var pageTemplate = template.Must(template.New("connect").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Link Google Home</title>
<style>
:root { color-scheme: light dark; --fg: #1f1f1f; --muted: #5f6368; --bg: #fff; --card: #f8f9fa; --line: #dadce0; --accent: #1a73e8; --ok: #188038; --error: #d93025; }
@media (prefers-color-scheme: dark) { :root { --fg: #e8eaed; --muted: #9aa0a6; --bg: #202124; --card: #292a2d; --line: #5f6368; --accent: #8ab4f8; --ok: #81c995; --error: #f28b82; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 600px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
p { margin: 0 0 12px; color: var(--muted); }
ol { padding-left: 20px; margin: 20px 0; }
li { margin-bottom: 16px; }
li strong { color: var(--fg); }
a { color: var(--accent); }
button { border: 0; border-radius: 6px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; color: #fff; background: #1a73e8; }
button:disabled { opacity: .6; cursor: default; }
label { display: block; margin-top: 8px; color: var(--fg); font-weight: 600; }
input { width: 100%; padding: 8px 10px; margin: 4px 0 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: 14px ui-monospace, SFMono-Regular, Menlo, monospace; }
code { background: var(--card); border: 1px solid var(--line); border-radius: 4px; padding: 0 4px; overflow-wrap: anywhere; }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--ok); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Link Google Home</h1>
<p>The Google Home tools speak to the Google Home app's private API as the account linked here. Google issues no token for that through a normal sign-in, so this takes a token from a browser sign-in. The gateway keeps the resulting master token, which acts as the whole Google account until its password changes or the device is removed at myaccount.google.com.</p>
<ol>
<li><strong>Sign in at Google's embedded setup.</strong> Open <a href="https://accounts.google.com/EmbeddedSetup" target="_blank" rel="noopener noreferrer">accounts.google.com/EmbeddedSetup</a> and sign in with the Google account that owns the home (a private window helps). Click <em>I agree</em>; the page then looks stuck, which is expected.</li>
<li><strong>Copy the <code>oauth_token</code> cookie.</strong> Open the developer tools (Application → Cookies → https://accounts.google.com) and copy the value of <code>oauth_token</code>. It starts with <code>oauth2_4/</code>, can be used once and expires within minutes, so paste it right away.</li>
<li><strong>Paste it here.</strong>
<form id="form" data-provider="{{.Provider}}" autocomplete="off">
<label for="email">Google account</label>
<input id="email" name="email" type="email" placeholder="you@gmail.com" spellcheck="false" required>
<label for="token">oauth_token</label>
<input id="token" name="token" type="password" placeholder="oauth2_4/…" spellcheck="false" required>
<div id="android-row" hidden>
<label for="android_id">android_id of the master token</label>
<input id="android_id" name="android_id" placeholder="16 hex digits" spellcheck="false">
</div>
<button name="submit" type="submit">Link account</button>
</form></li>
</ol>
<p>Moving an account from <code>ghome</code> or <code>GHOME_MASTER_TOKEN</code>: paste its master token (<code>aas_et/…</code>, the <code>master</code> field of the keychain item <code>piekstra.ghome</code>) instead, and the <code>android_id</code> from ghome's <code>config.json</code> (<code>GHOME_ANDROID_ID</code>).</p>
<div id="result" role="status"></div>
</main>
<script>{{.Script}}</script>
</body>
</html>
`))

// connectPage renders the sign-in page and returns it with its script.
func connectPage() ([]byte, string) {
	var out bytes.Buffer
	_ = pageTemplate.Execute(&out, map[string]any{"Provider": providerKey, "Script": template.JS(pageScript)})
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
