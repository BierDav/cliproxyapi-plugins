package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript reads the sign-in state and passport from the fragment, builds
// the Moodle mobile launch URL for single sign-on, and sends the sign-in to
// the host's OAuth callback as one JSON code, which the host accepts only for
// a pending sign-in of this provider. It never puts secrets in a URL.
const pageScript = `
const form = document.getElementById("form");
const result = document.getElementById("result");
const launch = document.getElementById("launch");
const params = new URLSearchParams(location.hash.slice(1));
const state = params.get("state") || "";
const passport = params.get("passport") || "";
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
function site() {
  let value = form.site.value.trim().replace(/\/+$/, "");
  if (value && !value.includes("://")) value = "https://" + value;
  return value;
}
function mode() {
  return form.querySelector("input[name=mode]:checked").value;
}
function update() {
  for (const section of form.querySelectorAll("[data-mode]")) {
    const active = section.dataset.mode === mode();
    section.hidden = !active;
    for (const input of section.querySelectorAll("input")) input.required = active;
  }
  const base = site();
  if (/^https:\/\/[^\s/]+/.test(base)) {
    const query = new URLSearchParams({service: "moodle_mobile_app", passport, urlscheme: "moodlemobile", confirmed: "1"});
    launch.href = base + "/admin/tool/mobile/launch.php?" + query;
    launch.removeAttribute("aria-disabled");
  } else {
    launch.removeAttribute("href");
    launch.setAttribute("aria-disabled", "true");
  }
}
if (!/^[0-9a-f]{32}$/.test(state) || !/^[0-9a-f]{32}$/.test(passport)) {
  form.hidden = true;
  show("Start this from the dashboard: add a Moodle credential there and open the link it shows.", false);
}
form.addEventListener("input", update);
update();
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const code = {site: site()};
  if (mode() === "sso") code.callback_url = form.callback_url.value.trim();
  if (mode() === "password") { code.username = form.username.value; code.password = form.password.value; }
  if (mode() === "token") code.token = form.token.value.trim();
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
    form.reset();
    form.hidden = true;
    show("Sent. The dashboard now checks the sign-in with Moodle and adds the account; you can close this tab.", true);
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
<title>Link a Moodle account</title>
<style>
:root { color-scheme: light dark; --fg: #1f2328; --muted: #59636e; --bg: #fff; --card: #f6f8fa; --line: #d1d9e0; --accent: #c2570c; --error: #d1242f; }
@media (prefers-color-scheme: dark) { :root { --fg: #f0f6fc; --muted: #9198a1; --bg: #0d1117; --card: #151b23; --line: #3d444d; --accent: #f98012; --error: #f85149; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
p { margin: 0 0 12px; color: var(--muted); }
label { display: block; margin-top: 12px; font-weight: 600; }
fieldset { border: 1px solid var(--line); border-radius: 6px; margin: 16px 0; padding: 8px 12px; }
fieldset label { display: inline-block; margin: 4px 16px 4px 0; font-weight: normal; }
section { margin: 12px 0; }
a.button, button { display: inline-block; border: 0; border-radius: 6px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; text-decoration: none; color: #fff; background: var(--accent); }
a.button[aria-disabled] { opacity: .5; pointer-events: none; }
button:disabled { opacity: .6; cursor: default; }
input[type=text], input[type=password], input[type=url] { width: 100%; padding: 8px 10px; margin: 6px 0; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: 14px ui-monospace, SFMono-Regular, Menlo, monospace; }
code { background: var(--card); border: 1px solid var(--line); border-radius: 4px; padding: 0 4px; }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--accent); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Link a Moodle account</h1>
<p>The gateway's Moodle tools use this account. It needs a site that allows the Moodle app (mobile web service).</p>
<form id="form" data-provider="{{.Provider}}" autocomplete="off">
<label for="site">Moodle address</label>
<input id="site" name="site" type="text" value="{{.Site}}" placeholder="https://moodle.example.edu" spellcheck="false" required>
<fieldset>
<legend>How do you sign in to Moodle?</legend>
<label><input type="radio" name="mode" value="sso" checked> Single sign-on (university login)</label>
<label><input type="radio" name="mode" value="password"> Moodle username and password</label>
<label><input type="radio" name="mode" value="token"> Access token</label>
</fieldset>
<section data-mode="sso">
<p>1. Sign in on Moodle. After the login Moodle offers to open the app: do not open it, copy the address of its link (it starts with <code>moodlemobile://token=</code>).</p>
<a id="launch" class="button" target="_blank" rel="noopener noreferrer" aria-disabled="true">Sign in on Moodle</a>
<label for="callback_url">2. Paste the copied link</label>
<input id="callback_url" name="callback_url" type="password" placeholder="moodlemobile://token=…" spellcheck="false">
</section>
<section data-mode="password" hidden>
<p>The password is only used once to request a token; it is not stored.</p>
<label for="username">Username</label>
<input id="username" name="username" type="text" spellcheck="false">
<label for="password">Password</label>
<input id="password" name="password" type="password">
</section>
<section data-mode="token" hidden>
<p>In Moodle open Preferences → Security keys and copy the key of the <em>Moodle mobile web service</em>.</p>
<label for="token">Token</label>
<input id="token" name="token" type="password" spellcheck="false">
</section>
<button name="submit" type="submit">Link account</button>
</form>
<div id="result" role="status"></div>
</main>
<script>{{.Script}}</script>
</body>
</html>
`))

// connectPage renders the sign-in page.
func connectPage(cfg pluginConfig) []byte {
	var out bytes.Buffer
	_ = pageTemplate.Execute(&out, map[string]any{"Provider": providerKey, "Site": cfg.SiteURL, "Script": template.JS(pageScript)})
	return out.Bytes()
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
