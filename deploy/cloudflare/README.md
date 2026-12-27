# Cloudflare remote access (P4)

Remote access = **Pages (static frontend) + Tunnel (local API) +
Access (optional outer gate) + Go password + TOTP**. No layer
replaces another: Cloudflare Access is an outer fence, the Go
daemon's own authentication (password + second factor, see
`internal/auth`) is always enforced, and remote login is refused
until a second factor is enrolled (fail closed).

> Status: this directory is the deployment package + the `ui.mode`
> semantics contract. Wiring `ui.mode=cf|both` into
> `internal/config` / `internal/api` (CORS origin, cookie flags,
> remote-session marking) is integration work for the parent agent;
> the current config validator still only accepts `local`. Nothing
> here has been run against a real Cloudflare account/tunnel yet.

## ui.mode semantics

| mode | Frontend | API bind | Who can reach it | Requirements |
|---|---|---|---|---|
| `local` (default) | embedded in Go binary | `127.0.0.1:8787` | this machine only | password optional-but-recommended; no 2FA requirement |
| `cf` | Cloudflare Pages (static) | `127.0.0.1:8787`, exposed **only** via cloudflared Tunnel | anyone with the hostname, gated by Access (optional) + Go password + **mandatory TOTP** | password set **and** 2FA enrolled, else daemon refuses remote logins (fail closed); `ui.cf_origin` = exact Pages origin for CORS |
| `both` | embedded **and** Pages | same as `cf` | local + remote | same as `cf`; local sessions stay local, tunnel sessions are marked `remote` in audit and can be revoked en masse |

Rules that hold in every mode:

- The API never binds `0.0.0.0` for remote access. LAN exposure is a
  separate explicit switch (`security.allow_lan`) and still requires
  authentication.
- `ui.cf_origin` must be the exact `https://<project>.pages.dev` (or
  custom-domain) origin — no wildcards. CORS + `Origin` checks reject
  everything else.
- Session cookies over the tunnel: `Secure; HttpOnly; SameSite=Lax`
  (cross-site Pages→Tunnel calls need `SameSite=None; Secure` **and**
  the exact-origin CORS allowlist; prefer serving the API under the
  same site, e.g. `agent.example.com` Pages + `api.example.com`
  Tunnel, so `Lax` keeps working).
- Closing remote access (mode back to `local`, or the UI switch)
  revokes **all** remote sessions immediately
  (`auth.Sessions.RevokeAllRemote`); local sessions survive.
- Dangerous remote actions (restore backup, disable 2FA, close
  remote, delete) require a single-use confirmation token
  (`auth.Confirmer`) on top of the session.
- Recovery codes are local-only: they cannot be used through the
  tunnel, even if valid.

## 1. Frontend on Pages

The frontend is a static single-page app with no build secrets. It
needs to know where the API lives:

- Copy `config.example.json` to the Pages project as `config.json`
  (or inject the same shape at build time) and set `api_base` to the
  Tunnel hostname, e.g. `https://api.example.com`.
- Deploy the static assets (`internal/api/static/` today; the
  frontend build output once split) with Wrangler or the dashboard:

  ```sh
  wrangler pages deploy ./dist --project-name private-agent
  ```

- `wrangler.toml.example` and `_headers.example` in this directory
  are starting points (rename without `.example`). The `_headers`
  file sets a restrictive CSP and `X-Frame-Options: DENY`; adjust
  `connect-src` to your exact API hostname.
- The Pages project holds **no secrets**: no tokens, no passwords,
  only the public `api_base`. Anything secret in a static asset is
  public.

## 2. Tunnel (cloudflared) to the local API

1. Create a tunnel (dashboard: Zero Trust → Networks → Tunnels, or
   `cloudflared tunnel create private-agent`).
2. Copy `cloudflared-config.yml.example` to
   `~/.cloudflared/config.yml`, fill in the tunnel ID, credentials
   file path and hostname. The ingress rule points at
   `http://127.0.0.1:8787` and ends with the mandatory
   `http_status:404` catch-all.
3. Route DNS: `cloudflared tunnel route dns private-agent api.example.com`
4. Run it: `cloudflared tunnel run private-agent`
   (install as a service for unattended use:
   `cloudflared service install`).
5. Health: the daemon's system page should show tunnel state; until
   that wiring lands, check `cloudflared tunnel info private-agent`
   and `curl https://api.example.com/healthz` from the phone network.
   Rollback is simply stopping cloudflared — the daemon keeps
   running locally.

Keep the credentials JSON (`~/.cloudflared/<tunnel-id>.json`) out of
git and out of backups shared with anyone; it is a bearer credential
for the tunnel.

## 3. Cloudflare Access (optional outer gate)

See `access-policy.md`. Short version: put an Access application in
front of the API hostname (and optionally the Pages hostname) with
an allowlist policy (your email / IdP group), short session
duration, and — important — **do not** treat Access as a substitute
for the Go password + TOTP. If Access is misconfigured open, the
daemon still fails closed; if Access is down, remote access is down
but local access is unaffected.

## 4. Model endpoint authentication (P4-05)

The test model endpoint currently has no key. Before formal remote
deployment it **must** get real authentication or a source-IP
allowlist; a public hostname in front of an unauthenticated model
endpoint is an open proxy. This is a deployment checklist item, not
something this package can enforce.

## Checklist before first remote login

- [ ] Password set locally; TOTP enrolled and recovery codes stored offline
- [ ] `ui.mode=cf` (or `both`), `ui.cf_origin` exact Pages origin
- [ ] Tunnel up, `https://api.…/healthz` reachable from phone
- [ ] Access policy allowlists only you (if used)
- [ ] Phone login → TOTP → view tasks → approve → dangerous-action
      confirmation → revoke remote session from local UI → phone
      session immediately invalid (P4-07 drill)
- [ ] Model endpoint has auth / IP allowlist
