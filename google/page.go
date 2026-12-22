package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript hands Google's answer (code or error, with the sign-in state)
// to the host's OAuth callback, which accepts it only for a pending sign-in
// of this provider, then removes the code from the address bar.
const pageScript = `
const result = document.getElementById("result");
const params = new URLSearchParams(location.search);
const state = params.get("state") || "";
const code = params.get("code") || "";
const error = params.get("error") || "";
history.replaceState(null, "", location.pathname);
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
async function send() {
  if (!/^[0-9a-f]{32}$/.test(state) || (!code && !error)) {
    show("Start this from the dashboard: add a Google credential there and sign in with the link it shows.", false);
    return;
  }
  try {
    const response = await fetch("/v0/management/oauth-callback", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      credentials: "omit",
      body: JSON.stringify({provider: result.dataset.provider, state, code, error}),
    });
    const answer = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(answer.error || "the gateway answered " + response.status);
    if (error) {
      show("Google did not link the account (" + error + "). You can close this tab and try again from the dashboard.", false);
    } else {
      show("Done. The dashboard now finishes linking the Google account; you can close this tab.", true);
    }
  } catch (e) {
    show("Not sent: " + e.message, false);
  }
}
send();
`

var pageTemplate = template.Must(template.New("callback").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Link a Google account</title>
<style>
:root { color-scheme: light dark; --fg: #1f1f1f; --muted: #5f6368; --bg: #fff; --accent: #188038; --error: #d93025; }
@media (prefers-color-scheme: dark) { :root { --fg: #e8eaed; --muted: #9aa0a6; --bg: #202124; --accent: #81c995; --error: #f28b82; } }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
#result { margin-top: 16px; font-weight: 600; color: var(--muted); }
#result.ok { color: var(--accent); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Link a Google account</h1>
<div id="result" role="status" data-provider="{{.Provider}}">Sending Google's answer to the dashboard…</div>
</main>
<script>{{.Script}}</script>
</body>
</html>
`))

// callbackPage renders the OAuth redirect page and returns it with its script.
func callbackPage() ([]byte, string) {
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
