package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
)

// pageScript reads the sign-in state from the fragment and sends the form,
// as JSON in the code, to the host's OAuth callback, which accepts it only
// for a pending sign-in of this provider. It never puts the password in a
// URL.
const pageScript = `
const form = document.getElementById("form");
const result = document.getElementById("result");
const state = new URLSearchParams(location.hash.slice(1)).get("state") || "";
function show(text, ok) {
  result.textContent = text;
  result.className = ok ? "ok" : "error";
}
function sync() {
  const imap = form.provider.value === "imap";
  for (const el of document.querySelectorAll("[data-imap]")) el.hidden = !imap;
  for (const el of document.querySelectorAll("[data-jmap]")) el.hidden = imap;
  form.smtp_host.required = imap;
}
form.provider.addEventListener("change", sync);
sync();
if (!/^[0-9a-f]{32}$/.test(state)) {
  form.hidden = true;
  show("Start this from the dashboard: add a Mail credential there and open the link it shows.", false);
}
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const imap = form.provider.value === "imap";
  const number = (v) => (v.trim() === "" ? 0 : Number(v));
  const account = {
    alias: form.alias.value.trim(),
    provider: form.provider.value,
    email: form.email.value.trim(),
    host: form.host.value.trim(),
    username: form.username.value.trim(),
    password: form.password.value,
    read_only: form.read_only.checked,
    drafts_only: form.drafts_only.checked,
    allowed_recipients: form.allowed_recipients.value.split(/[\s,]+/).filter(Boolean),
  };
  if (imap) {
    account.port = number(form.port.value);
    account.smtp_host = form.smtp_host.value.trim();
    account.smtp_port = number(form.smtp_port.value);
  } else {
    account.session_url = form.session_url.value.trim();
  }
  if (form.daily_send_limit.value.trim() !== "") account.daily_send_limit = number(form.daily_send_limit.value);
  form.submit.disabled = true;
  show("Sending…", true);
  try {
    const response = await fetch("/v0/management/oauth-callback", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      credentials: "omit",
      body: JSON.stringify({provider: form.dataset.provider, state, code: JSON.stringify(account)}),
    });
    const answer = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(answer.error || "the gateway answered " + response.status);
    form.password.value = "";
    form.hidden = true;
    show("Sent. The dashboard now signs in to the mailbox to check it and adds it; you can close this tab.", true);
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
<title>Add a mailbox</title>
<style>
:root { color-scheme: light dark; --fg: #1f2328; --muted: #59636e; --bg: #fff; --card: #f6f8fa; --line: #d1d9e0; --accent: #2563eb; --error: #d1242f; }
@media (prefers-color-scheme: dark) { :root { --fg: #f0f6fc; --muted: #9198a1; --bg: #0d1117; --card: #151b23; --line: #3d444d; --accent: #4f8cff; --error: #f85149; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 32px 16px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
main { max-width: 560px; margin: 0 auto; }
h1 { font-size: 22px; margin: 0 0 8px; }
h2 { font-size: 16px; margin: 24px 0 4px; }
p { margin: 0 0 12px; color: var(--muted); }
label { display: block; margin-top: 12px; font-weight: 600; }
label.check { font-weight: normal; display: flex; gap: 8px; align-items: center; }
small { display: block; color: var(--muted); font-weight: normal; }
input, select, textarea { width: 100%; padding: 8px 10px; margin-top: 4px; border: 1px solid var(--line); border-radius: 6px; background: var(--card); color: var(--fg); font: inherit; }
label.check input { width: auto; margin: 0; }
button { margin-top: 20px; border: 0; border-radius: 6px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; color: #fff; background: var(--accent); }
button:disabled { opacity: .6; cursor: default; }
[hidden] { display: none !important; }
#result { margin-top: 16px; font-weight: 600; }
#result.ok { color: var(--accent); }
#result.error { color: var(--error); }
</style>
</head>
<body>
<main>
<h1>Add a mailbox</h1>
<p>Agents reach this mailbox through the gateway's <strong>mail</strong> tools. The dashboard signs in once to check the details before it stores them. Adding an alias that exists replaces that mailbox; leave the password empty to keep its stored one.</p>
<form id="form" data-provider="{{.Provider}}" autocomplete="off">
<label>Alias<small>Names the mailbox in the tools: letters, digits, _ and -.</small><input name="alias" required pattern="[A-Za-z0-9_-]{1,64}" spellcheck="false"></label>
<label>Protocol<select name="provider"><option value="imap">IMAP + SMTP</option><option value="jmap">JMAP</option></select></label>
<label>Email address<input name="email" type="email" required spellcheck="false"></label>
<label>Server<small>The IMAP server, or for JMAP the host serving /.well-known/jmap.</small><input name="host" spellcheck="false" placeholder="mail.example.com"></label>
<label data-imap>IMAP port<small>TLS; default 993.</small><input name="port" type="number" min="1" max="65535" placeholder="993"></label>
<label data-imap>SMTP server<input name="smtp_host" spellcheck="false" placeholder="smtp.example.com"></label>
<label data-imap>SMTP port<small>Default 587 with STARTTLS; 465 is TLS.</small><input name="smtp_port" type="number" min="1" max="65535" placeholder="587"></label>
<label data-jmap>JMAP session URL<small>Optional; default https://&lt;server&gt;/.well-known/jmap.</small><input name="session_url" type="url" spellcheck="false" placeholder="https://jmap.example.com/.well-known/jmap"></label>
<label>Username<small>Default: the email address.</small><input name="username" spellcheck="false"></label>
<label>Password<small>An app password where the provider offers one.</small><input name="password" type="password"></label>
<h2>Guards</h2>
<p>What agents may do with this mailbox. Only the dashboard can change them.</p>
<label class="check"><input name="read_only" type="checkbox"> Read only: nothing can be sent, changed or deleted</label>
<label class="check"><input name="drafts_only" type="checkbox"> Drafts only: sends become drafts for you to send</label>
<label>Allowed recipients<small>Addresses or @domains, separated by commas. Empty allows everyone.</small><textarea name="allowed_recipients" rows="2" spellcheck="false"></textarea></label>
<label>Daily send limit<small>Default 100.</small><input name="daily_send_limit" type="number" min="0"></label>
<button name="submit" type="submit">Add mailbox</button>
</form>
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
