package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript reads the sign-in state from the fragment and sends the pasted
// token to the host's OAuth callback, which accepts it only for a pending
// sign-in of this provider. It never puts the token in a URL.
const pageScript = `
const form = document.getElementById("form");
const result = document.getElementById("result");
const state = new URLSearchParams(location.hash.slice(1)).get("state") || "";
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
if (!/^[0-9a-f]{32}$/.test(state)) {
  form.hidden = true;
  show("Start this from the dashboard: add a GitHub Actions credential there and open the link it shows.", false);
}
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const token = form.token.value.trim();
  if (!token) return;
  form.submit.disabled = true;
  show("Sending…", true);
  try {
    const response = await fetch("/v0/management/oauth-callback", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      credentials: "omit",
      body: JSON.stringify({provider: form.dataset.provider, state, code: token}),
    });
    const answer = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(answer.error || "the gateway answered " + response.status);
    form.token.value = "";
    form.hidden = true;
    show("Sent. The dashboard now checks the token with GitHub and adds the account; you can close this tab.", true);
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
<title>Add a GitHub Actions account</title>
<style>
:root { color-scheme: light dark; --fg: #1f2328; --muted: #59636e; --bg: #fff; --card: #f6f8fa; --line: #d1d9e0; --accent: #1f883d; --error: #d1242f; }
@media (prefers-color-scheme: dark) { :root { --fg: #f0f6fc; --muted: #9198a1; --bg: #0d1117; --card: #151b23; --line: #3d444d; --accent: #2ea043; --error: #f85149; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
p { margin: 0 0 12px; color: var(--muted); }
ol { padding-left: 20px; margin: 20px 0; }
li { margin-bottom: 16px; }
li strong { color: var(--fg); }
a.button, button { display: inline-block; border: 0; border-radius: 6px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; text-decoration: none; color: #fff; background: var(--accent); }
button:disabled { opacity: .6; cursor: default; }
input { width: 100%; padding: 8px 10px; margin: 8px 0; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: 14px ui-monospace, SFMono-Regular, Menlo, monospace; }
code { background: var(--card); border: 1px solid var(--line); border-radius: 4px; padding: 0 4px; }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--accent); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Add a GitHub Actions account</h1>
<p>The token is created for the GitHub account that is signed in on github.com, so sign in there as the account to add first (a private window helps with several accounts).</p>
<ol>
<li><strong>Create the token.</strong> The form opens with its name, expiration and permissions filled in. Under <em>Repository access</em> choose <strong>All repositories</strong>, then <em>Generate token</em> and copy it.<br><br>
<a class="button" href="{{.Link}}" target="_blank" rel="noopener noreferrer">Create the token on GitHub</a></li>
<li><strong>Paste it here.</strong>
<form id="form" data-provider="{{.Provider}}" autocomplete="off">
<input name="token" type="password" placeholder="github_pat_…" spellcheck="false" required>
<button name="submit" type="submit">Add account</button>
</form></li>
</ol>
<p>Permissions: {{range $i, $p := .Permissions}}{{if $i}}, {{end}}<code>{{$p}}</code>{{end}}.</p>
<div id="result" role="status"></div>
</main>
<script>{{.Script}}</script>
</body>
</html>
`))

// connectPage renders the sign-in page and returns it with its script.
func connectPage(cfg pluginConfig) ([]byte, string) {
	var out bytes.Buffer
	_ = pageTemplate.Execute(&out, map[string]any{"Link": tokenLink(cfg), "Provider": providerKey,
		"Permissions": cfg.Permissions, "Script": template.JS(pageScript)})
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
