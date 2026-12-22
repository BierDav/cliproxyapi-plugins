package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript reads the sign-in state from the fragment, links to the token
// page of the entered Sentry server, and sends the sign-in to the host's OAuth
// callback as one JSON code, which the host accepts only for a pending sign-in
// of this provider. It never puts the token in a URL.
const pageScript = `
const form = document.getElementById("form");
const result = document.getElementById("result");
const create = document.getElementById("create");
const plain = document.getElementById("plain");
const state = new URLSearchParams(location.hash.slice(1)).get("state") || "";
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
function origin() {
  let value = form.site.value.trim();
  if (value && !value.includes("://")) value = "https://" + value;
  try {
    const url = new URL(value);
    if (url.protocol === "https:" || url.protocol === "http:") return url.origin;
  } catch {}
  return "";
}
function update() {
  const base = origin();
  plain.hidden = !base.startsWith("http:");
  if (base) {
    create.href = base + "/settings/account/api/auth-tokens/new-token/";
    create.removeAttribute("aria-disabled");
  } else {
    create.removeAttribute("href");
    create.setAttribute("aria-disabled", "true");
  }
}
if (!/^[0-9a-f]{32}$/.test(state)) {
  form.hidden = true;
  show("Start this from the dashboard: add a Sentry credential there and open the link it shows.", false);
}
form.addEventListener("input", update);
update();
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const code = {site: origin(), token: form.token.value.trim(), name: form.elements.name.value.trim()};
  if (!code.site) { show("Enter the address of your Sentry server.", false); return; }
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
    show("Sent. The dashboard now checks the token with Sentry and adds the account; you can close this tab.", true);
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
<title>Link a Sentry account</title>
<style>
:root { color-scheme: light dark; --fg: #1f2328; --muted: #59636e; --bg: #fff; --card: #f6f8fa; --line: #d1d9e0; --accent: #6a4fc4; --ok: #5a3fb4; --error: #d1242f; }
@media (prefers-color-scheme: dark) { :root { --fg: #f0f6fc; --muted: #9198a1; --bg: #0d1117; --card: #151b23; --line: #3d444d; --ok: #b3a1f0; --error: #f85149; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
p { margin: 0 0 12px; color: var(--muted); }
label { display: block; margin-top: 20px; font-weight: 600; }
a.button, button { display: inline-block; border: 0; border-radius: 6px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; text-decoration: none; color: #fff; background: var(--accent); }
a.button[aria-disabled] { opacity: .5; pointer-events: none; }
button { margin-top: 20px; }
button:disabled { opacity: .6; cursor: default; }
input { width: 100%; padding: 8px 10px; margin: 6px 0; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: 14px ui-monospace, SFMono-Regular, Menlo, monospace; }
table { border-collapse: collapse; margin: 0 0 12px; }
th, td { text-align: left; padding: 4px 24px 4px 0; border-bottom: 1px solid var(--line); font-weight: normal; }
#plain { color: var(--error); }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--ok); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Link a Sentry account</h1>
<p>The gateway's Sentry tools use this account. You can link several, on sentry.io and on any self-hosted server; start a new sign-in for each.</p>
<form id="form" data-provider="{{.Provider}}" autocomplete="off">
<label for="site">Sentry address</label>
<input id="site" name="site" type="text" value="{{.Site}}" placeholder="https://sentry.example.com" spellcheck="false" required>
<p id="plain" hidden>This address uses http, so the token is sent unencrypted.</p>
<label for="token">Personal token</label>
<p>Create a token on that server with these permissions, then paste it here. For read-only access choose Read everywhere.</p>
<table>
<tr><th>Project</th><td>Read &amp; Write</td></tr>
<tr><th>Team</th><td>Read &amp; Write</td></tr>
<tr><th>Issue &amp; Event</th><td>Read &amp; Write</td></tr>
<tr><th>Organization</th><td>Read</td></tr>
</table>
<a id="create" class="button" target="_blank" rel="noopener noreferrer" aria-disabled="true">Create a token on Sentry</a>
<input id="token" name="token" type="password" placeholder="sntryu_…" spellcheck="false" required>
<label for="name">Name (optional)</label>
<p>A short name that agents use to choose this account, such as “work”.</p>
<input id="name" name="name" type="text" maxlength="60" spellcheck="false">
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
	site := cfg.SiteURL
	if site == "" {
		site = saasURL
	}
	var out bytes.Buffer
	_ = pageTemplate.Execute(&out, map[string]any{"Provider": providerKey, "Site": site, "Script": template.JS(pageScript)})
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
