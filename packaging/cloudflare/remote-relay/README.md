# Canary remote relay Worker

The Cloudflare Worker and Durable Object that relay `canary app --remote`.
Deployment needs a separate explicit owner instruction every time.

## Names that must not change

The Worker name `ibkr-remote-relay`, the `/healthz` service value, the
`RELAY_SESSION` binding, the `RelaySession` class and its migration, the route
cookie `ibkr_remote_route` and the local-storage key `ibkrRemoteRoute` pin the
existing Durable Object namespace and the paired devices. Renaming any of them
needs a separately authorised state-transfer deployment.

## Deploy

The helper needs Node.js 22 or later and nothing else: no npm install, no
Wrangler login. `deploy.json` owns the Worker identity, compatibility
settings, binding and migration history.

Supply `CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_API_TOKEN` through the
environment from a secret manager, never in a source file or on the command
line. The token needs Workers Scripts Write on the intended account (Read
suffices for `--check`).

```sh
cd packaging/cloudflare/remote-relay
node deploy.js --check
node deploy.js --deploy     # only after owner authorisation
```

- The helper updates an existing relay only. A missing Worker is an error,
  never permission to create or reset one. Initial provisioning and future
  migrations need their own owner-authorised procedure.
- It requires migration tag `v1`, the `RelaySession` binding and the declared
  compatibility date and flags, and refuses drift; it never repairs it.
- It replaces script content only, through Cloudflare's
  [Replace Worker Script Content API](https://developers.cloudflare.com/api/resources/workers/subresources/scripts/subresources/content/methods/update/),
  so secrets, extra bindings, limits and the
  Durable Object namespace are kept. It never writes routes, domains, DNS or
  workers.dev settings, and never resends the `v1` migration.
- Errors, unexpected responses and redirects fail closed. Requests time out
  after 30 seconds and are never retried: after a failed upload, inspect
  Cloudflare before deciding to retry.
- The settings check detects concurrent changes but is not a lock. Coordinate
  deployments with other operators.

A first domain attachment is done in the dashboard: Workers & Pages,
`ibkr-remote-relay`, Settings, Domains & Routes, add custom domain
`remote.osauer.dev` in zone `osauer.dev`, wait for the certificate, then:

```sh
curl https://remote.osauer.dev/healthz
```

## Tests

```sh
node --test test/*.test.js
```

`make remote-relay-check` runs the same tests from the repository root. They
use a synthetic loopback server and make no Cloudflare request, so they prove
nothing about the live deployment.
