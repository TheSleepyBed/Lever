# Cloudflare Access policy (optional outer gate, P4-02)

Access is defense-in-depth in front of the tunnel hostname. It never
replaces the daemon's own password + TOTP: if this policy is deleted
or misconfigured, remote login still fails closed in Go; if Access
is unavailable, only remote access is affected.

## Application

- Type: Self-hosted
- Hostname: `api.example.com` (the tunnel hostname). Optionally a
  second application for the Pages hostname so the login page itself
  is not public.
- Session duration: short (e.g. 12h max; approvals are sensitive).
- Identity providers: only the one(s) you actually use.

## Policy

- Action: Allow
- Include: Emails → exactly your address (or your IdP group).
  Never "Everyone", never a whole email domain you do not control.
- Require (optional, recommended): country / device posture if your
  plan supports it; MFA at the IdP if available.
- No Bypass policies. A bypass for "health checks" would expose the
  API login surface; `/healthz` returns no data, but keep the rule
  simple and total.

## Service tokens

Do not create Access service tokens for the agent UI. If a future
machine client needs API access, it gets its own scoped credential
in the daemon, not a tunnel-wide bypass.

## Verification

1. Incognito window → `https://api.example.com/` → Access login
   first, then the daemon login (password + TOTP). Both must appear;
   either one alone means a layer is missing.
2. A different email is rejected by Access.
3. Disable the Access application → daemon login still required and
   remote login still requires TOTP.
