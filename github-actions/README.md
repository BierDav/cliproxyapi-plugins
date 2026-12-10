# GitHub Actions credentials

This C-ABI plugin keeps GitHub fine-grained personal access tokens as host
credentials, one per GitHub account, so a service that runs GitHub Actions
workflows with several accounts can read its tokens from the CLIProxyAPI host
(through the management API) instead of keeping its own secret. The
credentials serve no model and are never used for requests through the
gateway.

Build with Go 1.26+ and a C compiler:

```sh
make test
make build   # dist/cliproxyapi-github-actions.so
```

Install the library at
`<plugins dir>/linux/<amd64-or-arm64>/cliproxyapi-github-actions.so` and enable
`plugins.configs.cliproxyapi-github-actions.enabled: true`. The provider key is
`github-actions`.

## Adding an account

GitHub has no OAuth flow that issues a personal access token, so the sign-in
is a page the plugin serves:

1. Start a **GitHub Actions** sign-in on the dashboard's credentials page (or
   `GET /v8/management/oauth/auth-url?provider=github-actions`) and open its
   link. It points at `/v0/resource/plugins/cliproxyapi-github-actions/connect`
   with the sign-in state in the URL fragment, which browsers never send to a
   server.
2. Sign in to github.com as the account to add, then follow the page's link
   to GitHub's token form. Name, description, expiration and permissions are
   filled in from the plugin settings; choose **All repositories** under
   *Repository access* (GitHub has no parameter for it) and generate the
   token.
3. Paste the token into the page. The page posts it to the host's OAuth
   callback (`POST /v0/management/oauth-callback`) as the sign-in's code,
   which the host accepts only for a pending sign-in of this provider. The
   token never appears in a URL.

The plugin then asks GitHub's `/user` whose token it is and saves
`github-actions-<login>.json`:

```json
{"type": "github-actions", "login": "octocat", "email": "octocat", "user_id": 1,
 "token": "github_pat_…", "expires_at": "2027-01-01T00:00:00Z", "checked_at": "…"}
```

`email` repeats the login, because the dashboard names a credential by it, and
`expires_at` is GitHub's expiry of a fine-grained token. Signing in again with
a new token of the same account replaces the file; deleting the credential
removes the account. Every twelve hours the host refreshes the credential,
which checks the token with GitHub again, so an expired or revoked token shows
as a failed credential.

## Usage

The plugin is also the credentials' quota provider, so the dashboard shows
each account's Actions minutes this month against its plan's included
minutes (2,000 on Free, 3,000 on Pro), with the reset at the start of the
next month (UTC). It counts the minutes as GitHub bills them: only private
repositories use included minutes, a Windows minute counts twice and a macOS
minute ten times. Once GitHub bills anything for Actions, the included
minutes are used up and the amount shows as well. Reading the billing report
needs the token's **Plan** (read) permission.

## Settings

| Field | Default | Meaning |
| --- | --- | --- |
| `public_base_url` | (none) | Origin the dashboard is opened on, for example `https://ai.example.com`. Without it the sign-in link is a path, which the dashboard opens on its own origin. |
| `token_name` | `GitHub Actions` | Token name prefilled in GitHub's form (at most 40 characters). |
| `token_description` | `Runs GitHub Actions workflows on this account` | Token description prefilled in GitHub's form. |
| `token_expires_in` | `366` | Token lifetime in days (1 to 366), or `none`. |
| `token_permissions` | `actions=write,administration=write,contents=write,secrets=write,workflows=write,metadata=read,plan=read` | Permissions prefilled in GitHub's form, as `name=read` or `name=write`. The default lets a service create a private repository, write its workflow, dispatch runs and read the account's Actions minutes (`plan`). |

## Security

The sign-in page is a plugin resource, which the host serves without
management authentication. It holds no secret: it only reads the state from
its own fragment and posts to the host's callback, and its Content Security
Policy allows nothing but its own inline script and requests to its origin.
Someone who learns a pending sign-in's state within its fifteen minutes could
add a token of their own account, so treat a sign-in link like an OAuth one.
