# Payment Rail v2

A crypto-to-fiat payment rail, built as a modular monolith in Go + PostgreSQL, designed for banks and fintechs to plug into as a settlement rail: collect crypto, settle fiat to bank accounts. Every fiat currency, crypto asset, collection partner, settlement partner, and compliance provider is addable via configuration, without a redeploy.

See [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) for the full design (module map, ledger schema, session state machine, corridor/provider config).

## Stack

Go, PostgreSQL (`pgx`, `golang-migrate`, no ORM), `chi` for HTTP routing, goroutine+ticker background workers.

## Layout

```
cmd/
  server/       the main HTTP app — every module wired together (see cmd/server/router.go)
  ratefetcher/  standalone service: fetches USD/<fiat> from CoinMarketCap every 20 min, writes to Postgres
  adminctl/     one-off provisioning CLI (create admin accounts, make the HD wallet .env values)
internal/
  ledger/       double-entry source of truth for every value movement
  tenant/       bank/fintech onboarding, KYB, API credentials
  corridor/     asset × network × fiat currency config, provider bindings, limits
  compliance/   KYB/transaction screening, manual hold queue, Travel Rule
  rate/         FX rate aggregation, locking, the persisted "current rate" pipeline
  session/      the orchestrator: corridor lookup → compliance → rate lock → deposit instructions
  treasury/     crypto collection (self-custody HD wallets + partner-custodied adapters)
  settlement/   fiat payout dispatch, retries, reversals
  notification/ webhook + email delivery to tenants and ops
  platform/     shared infra — db, config, gateway (tenant auth), adminauth, eventbus
migrations/     golang-migrate SQL migrations, applied automatically on startup
docs/           architecture and build-order docs
```

## Running it

### Docker Compose (recommended)

Brings up the main server, the deposit watcher and the rate fetcher as independent containers:

```
docker compose up
```

- Server listens on `:3700`, health at `/v2/health`.
- Postgres is reachable from the host at `localhost:5433` (not 5432, to avoid clashing with a native install).
- To run just the server (Postgres comes up automatically since it's a dependency):
  ```
  docker compose up payment-engine-v2
  ```
- The rate fetcher (`ratefetcher`) is fully independent — it never needs the server running, only Postgres.
- The deposit watcher (`deposit-watcher`, `cmd/watcher`) polls the chains for payments to the addresses the server issues. It restarts on its own, starts watching an address the moment it's issued (Postgres LISTEN/NOTIFY), and stops once the deposit is confirmed or the address has gone unpaid for `WATCHER_MAX_WATCH_AGE`. Enable the chains in `.env` (`BITCOIN_ENABLED`, `ETHEREUM_ENABLED`, `BSC_ENABLED`, `TRON_ENABLED` and their `*_API_URL`/`*_API_KEY`).
- With `SWEEPER_ENABLED=true` the same container runs the sweeper, which moves confirmed deposits out of our HD addresses (to a tenant-supplied parent's main address, otherwise to the platform's — `GET /v2/admin/hd-wallet`). A sweep sends the on-chain balance less the network fee; deposits count as swept only once the sweep confirms; an address isn't reused while it holds unswept money; failed sweeps are retried (`SWEEP_MAX_ATTEMPTS`, `SWEEP_RETRY_DELAY`) and then paged to Telegram. USDT sweeps are topped up with gas from the platform gas wallet first — keep it funded. Tron sweeps need `TRON_GRPC_ENDPOINT`. When a session expires unpaid (30 minutes) its address is released and no longer watched, so a payment sent later isn't recorded; if a sweep finds more on an HD address than the deposits on record, ops get an "Unrecorded Funds Swept" Telegram page once it confirms, listing the sessions that recently expired on that address.

### Sandbox environment

A second, fully independent deployment (own database, own ports, own config) with fake compliance/treasury/settlement providers instead of real ones — same codebase, same API shape. See [`docs/SANDBOX_PLAN.md`](docs/SANDBOX_PLAN.md) for the full design.

Bring both stacks up together — one command per file starts every container in it, not one command per container:

```
docker compose -f docker-compose.yml up -d --build
docker compose -f docker-compose.sandbox.yml up -d --build
```

(drop `--build` once the images already reflect your current code — faster startup)

- Sandbox server: `:3701` (main stack stays on `:3700`). Sandbox Postgres: `:5434` (main stack stays on `:5433`).
- One-time: `.env.sandbox` ships with a placeholder `TENANT_SECRET_ENCRYPTION_KEY` — replace it with a real one (`openssl rand -hex 32`), same as `.env.example`'s.
- One-time: provision a sandbox admin account — the same `adminctl` command from [Provisioning](#provisioning) below, but with `DATABASE_URL`/`TENANT_SECRET_ENCRYPTION_KEY` pointed at the sandbox database (`localhost:5434`/`2settle_sandbox`) and `.env.sandbox`'s key, instead of `.env`'s.
- Corridors are seeded automatically at startup from `.env.sandbox`'s `SANDBOX_CORRIDORS` (default `USDT:SANDBOX:NGN`) — no manual corridor/provider-binding setup needed.
- Tear down: `docker compose -f docker-compose.sandbox.yml down` (add `-v` to also wipe the sandbox database).

For crypto collection through **Busha Business sandbox**, see [Busha sandbox setup](docs/BUSHA_SANDBOX.md). This uses real sandbox API calls and signed transfer webhooks while retaining simulated compliance and fiat settlement.

### Against a database outside Docker

Build and run the server image standalone, pointing at any reachable Postgres:

```
docker build -f cmd/server/Dockerfile -t payment-engine-v2-server .
docker run -p 3700:3700 --env-file .env \
  -e DATABASE_URL="postgres://user:pass@host:5432/dbname?sslmode=disable" \
  payment-engine-v2-server
```

If that Postgres is running on your own machine (not in a container), use `host.docker.internal` instead of `localhost` in `DATABASE_URL` — the container's `localhost` refers to itself.

### Locally, without Docker

```
go run ./cmd/server
```

Requires `DATABASE_URL` and `TENANT_SECRET_ENCRYPTION_KEY` set (see `.env.example`) — migrations apply automatically on startup.

For a live-reloading dev server (rebuilds and restarts on every `.go` change), use [air](https://github.com/air-verse/air) — configured in `.air.toml`, pinned as a Go tool dependency in `go.mod`, no separate install needed:

```
go tool air
```

## Configuration

Copy `.env.example` to `.env` and fill in what you need. Only `DATABASE_URL` and `TENANT_SECRET_ENCRYPTION_KEY` are required; everything else defaults to sensible values or "disabled" until configured — see the comments in `.env.example` for what each section controls (rate providers, treasury/collection adapters, self-custody chains, settlement providers, notifications).

`cmd/ratefetcher` and `cmd/adminctl` are separate binaries with their own minimal env surfaces — see `.env.example`'s `cmd/ratefetcher` section for the fetcher.

## Provisioning

There's no self-service admin signup. Create the first admin account with:

```
go run ./cmd/adminctl -email=you@example.com
```

(a random password is generated and printed once if `-password` is omitted). HD (self-custody) wallets use v1's `.env` values, `HD_SEED_ENCRYPTION_KEY` and `HD_SEED_PHRASE_ENCRYPTED`. To make them for a new wallet, or from existing words on stdin:

```
go run ./cmd/adminctl -init-wallet
go run ./cmd/adminctl -encrypt-seed
```

Both print the lines to add to `.env` and store nothing. A tenant's own parent mnemonic is set with `PUT /v2/admin/tenants/{id}/hd-parent`; their addresses are then derived from it and swept to its main address.

Who pays the recipient follows who gets the crypto (`sessions.collection_mode`, fixed when the address is reserved):

- `platform` (platform-seed HD address): swept to our hot wallet, paid out by Hyparrow.
- `merchant` (set per asset by ops): crypto goes to the merchant's wallet, settled by WhatsApp instruction.
- `tenant` (the tenant's registered wallet, or an address from its own parent mnemonic): no payout by us and no ledger postings. The settlement waits in `awaiting_tenant_payout`; the `settlement.awaiting_tenant_payout` webhook and `GET /v2/sessions/{id}/payout` give the recipient payout and our share (the spread) with the `PROFIT_ACCOUNT_*` account to pay it to. The tenant reports with `POST /v2/sessions/{id}/payout`: `paid` (with a reference) settles; `failed` is recorded, emails ops, and keeps waiting. Ops can also complete it with `POST /v2/admin/settlements/{id}/complete`.

## API surface

All routes are versioned under `/v2`.

- **Public, unauthenticated**: `GET /v2/health`, `GET /v2/rate/{fiatCurrency}` — the current published FX rate (e.g. `/v2/rate/NGN`).
- **Tenant-authenticated** (API key + HMAC signature): `POST /v2/sessions`, `GET /v2/sessions/{id}`, and `GET`/`POST /v2/sessions/{id}/payout` for tenant-collected sessions (see Provisioning).
- **Admin-authenticated** (`POST /v2/admin/login` to get a token): tenant onboarding, corridor entitlements, compliance hold review, settlement retry/reversal, notification dead-letter queue, ledger reconciliation — see `cmd/server/router.go` for the full list.
- **Inbound webhooks** (self-verified by signature, not tenant/admin auth): settlement provider callbacks, Busha deposit notifications.

Full OpenAPI 3.0 spec: [`docs/openapi.yaml`](docs/openapi.yaml) — hand-maintained, update it alongside any route change in `cmd/server/router.go`.

Browse Swagger UI at [/v2/docs](/v2/docs) on the server (locally, http://localhost:3700/v2/docs). The raw specification is at `/v2/docs/openapi.yaml`. Both routes are unauthenticated.

With `APP_ENV=production` the server serves only [the public specification](docs/openapi-public.yaml). Update it separately when tenant-facing operations change. Other environments serve the full internal specification, so restrict access to those environments. For deployments outside Docker, include the appropriate YAML file in `docs/` under the server working directory.

Without a running server, view it with:

```
npx @redocly/cli preview-docs docs/openapi.yaml
```

or paste its contents into [editor.swagger.io](https://editor.swagger.io).

## Testing

Tests are integration tests against a real Postgres (no mocks for the database) — set `TEST_DATABASE_URL` (`.env` is loaded automatically; see `.env.example`) and run:

```
go test ./...
```

`TEST_DATABASE_URL` is intentionally separate from `DATABASE_URL` — tests write real rows and don't all clean up after themselves, so pointing them at your dev database lets fixture data pile up there. Point it at any Postgres database (dockerized or native) reachable from your machine, and run migrations against it once (any binary in `cmd/` applies them automatically on startup) before running tests the first time.

Some tests share state across packages against the same test database; if you see flakiness running the full suite in parallel, run serially instead:

```
go test -p 1 ./...
```

## Migrations

Plain SQL files under `migrations/`, applied automatically by every binary (`cmd/server`, `cmd/ratefetcher`, `cmd/adminctl`) on startup via `golang-migrate` — no separate migrate step required.
