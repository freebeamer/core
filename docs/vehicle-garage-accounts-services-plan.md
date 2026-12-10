# Vehicle, garage and accounts services

Status: Phases 1 (accounts) and 2 (garage) implemented and merged in [freebeamer/accounts](https://github.com/freebeamer/accounts) and [freebeamer/garage](https://github.com/freebeamer/garage), 2026-12-10. Sign-in goes through [freebeamer/auth](https://github.com/freebeamer/auth). Phases 3 (vehicle registry), 4 (map iterations) and 5 (live sessions) implemented and merged in [freebeamer/vehicles](https://github.com/freebeamer/vehicles). Phase 5's recovery of missed readings uses the relay endpoint from [relay#2](https://github.com/freebeamer/relay/pull/2) (deployed). Phase 6 (clients and relay): the desktop ([desktop#2](https://github.com/freebeamer/desktop/pull/2)) and mobile ([mobile#4](https://github.com/freebeamer/mobile/pull/4)) changes are merged, and the garage discovery document is merged ([garage#2](https://github.com/freebeamer/garage/pull/2)). Account tokens at the relay ([relay#3](https://github.com/freebeamer/relay/pull/3)) are merged and deployed. Phase 7 (history transfers) is merged in [vehicles#4](https://github.com/freebeamer/vehicles/pull/4) and [garage#3](https://github.com/freebeamer/garage/pull/3). It is off until a deployment sets a server key. Key rotation ([vehicles#5](https://github.com/freebeamer/vehicles/pull/5), [garage#4](https://github.com/freebeamer/garage/pull/4)) and the desktop's Transfers view ([desktop#3](https://github.com/freebeamer/desktop/pull/3)) followed.

## Goal

Register every car a garage works on. Each car has an ECU model (shared by
many cars), one profile, a history of map iterations (full BIN + definition),
and every live reading transmitted while it was connected. Every iteration and
every live session records the logged-in technician who did the work.

## Decisions taken

| Question | Decision |
|---|---|
| Where vehicle data lives | New services, not the relay. The relay only transports live communication. |
| Services | `auth` (existing: usernames, passwords, sessions), `accounts` (garage memberships, roles, rights), `garage` (the shop itself), `vehicles` (cars, ECU models, profiles, maps, recorded readings). |
| Sign-in | Everyone signs in at `auth`. The auth session is exchanged at `accounts` for a 15-minute garage access token; accounts checks the session with auth on every exchange. Accounts stores no passwords. |
| Technician | The currently logged-in account. It is taken from the access token, never typed in. |
| Map iterations | Full BIN and definition bytes are stored, de-duplicated by SHA-256. |
| Retention | Readings linked to a vehicle are kept forever. Unlinked readings keep the relay's rolling cleanup. |
| Deployment | Three containers: `freebeamer-accounts`, `freebeamer-garage`, `freebeamer-vehicles`, next to `freebeamer-relay`. |
| Database | A new FreeBeamer `postgres:16` container with its own named volume, in the same compose file. One database and one role per service (`accounts`, `garage`, `vehicles`); no service can read another's tables. Separate from the Pact project's Postgres. The relay keeps its SQLite buffer. |
| After a transfer | Approving only sends the history. Nothing is archived or changed at Garage A. |
| Cars changing garage | Federated: B requests history from A's server by VIN. A must approve each request by hand, and can turn incoming requests off entirely. B seeds a new vehicle from A's signed bundle. |

## Service boundaries

```
 desktop / mobile ──login──▶ auth ──session
        │
        ├──session──▶ accounts ──introspect──▶ auth
        │             └─signs access token (account, garage, rights)
        │                                   ▲ public key
        │ token                             │
        ├──────────▶ garage    (verifies token locally)
        ├──────────▶ vehicles  (verifies token locally)
        │
 phone ──samples──▶ relay ──live feed──▶ vehicles ingester (permanent copy)
                      └──▶ desktop live view (unchanged)
```

- **auth** (the existing freebeamer/auth) owns identity: usernames, passwords
  and sessions. Other services ask it who a session belongs to
  (`POST /v1/introspect`).
- **accounts** owns authorization: accounts keyed by auth tuner ID,
  membership of garages, and roles → rights. It exchanges an auth session for
  a short-lived signed access token (Ed25519). Other services verify it with
  the accounts public key. They never call auth or accounts per request.
- **garage** owns the shop: name, address and contact details, the devices and
  adapters it has paired, and its settings. It does not own people. Membership
  and rights are in accounts.
- **vehicles** owns everything about a car. It only ever refers to accounts and
  garages by ID.
- **relay** keeps its current job: it pairs devices, receives samples and fans
  them out live. Its rolling buffer stays a buffer.

Each service is a new Go module in `go.work` (`accounts/`, `garage/`,
`vehicles/`) with the same layout as `relay/`: a `Store` interface, numbered
SQL migrations, and a `cmd/` entry point. Each service has its own database.
No service reads another service's tables.

## accounts

```sql
CREATE TABLE accounts (
  id           UUID PRIMARY KEY,        -- the auth tuner ID
  username     TEXT UNIQUE,             -- from auth; NULL until first sign-in
  created_at   TIMESTAMPTZ NOT NULL,
  last_seen_at TIMESTAMPTZ
);

CREATE TABLE roles (
  id   TEXT PRIMARY KEY,                -- owner, manager, technician, viewer
  name TEXT NOT NULL,
  rank INTEGER NOT NULL UNIQUE          -- nobody grants above their own rank
);

CREATE TABLE role_rights (
  role_id TEXT NOT NULL REFERENCES roles(id),
  right   TEXT NOT NULL,                -- see "Rights" below
  PRIMARY KEY (role_id, right)
);

CREATE TABLE memberships (              -- account ↔ garage, many-to-many
  account_id UUID NOT NULL REFERENCES accounts(id),
  garage_id  UUID NOT NULL,             -- owned by the garage service
  role_id    TEXT NOT NULL REFERENCES roles(id),
  created_at TIMESTAMPTZ NOT NULL,
  created_by UUID REFERENCES accounts(id),
  revoked_at TIMESTAMPTZ,
  PRIMARY KEY (account_id, garage_id)
);
```

`POST /v1/tokens` with the auth session as bearer token picks one garage and
returns the access token: `account_id` (tuner ID), username, `garage_id`, role,
rights, and an expiry of 15 minutes that never outlives the auth session.
Logging out or revoking the tuner at auth, or removing the membership, stops
new tokens at once; a token already issued lasts until it expires.

### Rights

`garage.manage`, `members.manage`, `devices.pair`, `vehicles.read`,
`vehicles.write`, `maps.read`, `maps.upload`, `live.record`, `live.read`,
`vehicles.transfer`, `vehicles.transfer.approve`.
A technician gets `vehicles.read/write`, `maps.read/upload`, `live.record/read`.

## garage

```sql
CREATE TABLE garages (
  id         UUID PRIMARY KEY,
  name       TEXT NOT NULL,
  address    TEXT,
  phone      TEXT,
  created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE garage_devices (           -- phones/adapters; links to a relay client
  id              UUID PRIMARY KEY,
  garage_id       UUID NOT NULL REFERENCES garages(id),
  relay_client_id TEXT NOT NULL UNIQUE, -- relay clients.id
  label           TEXT NOT NULL,
  kind            TEXT NOT NULL,        -- phone, adapter
  created_at      TIMESTAMPTZ NOT NULL,
  retired_at      TIMESTAMPTZ
);

CREATE TABLE garage_settings (
  garage_id                  UUID PRIMARY KEY REFERENCES garages(id),
  incoming_transfers_enabled BOOLEAN NOT NULL DEFAULT TRUE,
  updated_by                 UUID NOT NULL,   -- account_id
  updated_at                 TIMESTAMPTZ NOT NULL
);

CREATE TABLE garage_settings_audit (
  id         BIGSERIAL PRIMARY KEY,
  garage_id  UUID NOT NULL REFERENCES garages(id),
  setting    TEXT NOT NULL,
  old_value  TEXT,
  new_value  TEXT NOT NULL,
  changed_by UUID NOT NULL,
  changed_at TIMESTAMPTZ NOT NULL
);
```

Pairing a phone becomes a `devices.pair` action by a logged-in account. That
replaces handing out the relay admin token (phase 6).

## vehicles

```sql
CREATE TABLE ecu_models (               -- one row, many vehicles
  id                   UUID PRIMARY KEY,
  vendor               TEXT NOT NULL,   -- Bosch
  family               TEXT NOT NULL,   -- MEVD17.2.6
  checksum_provider_id TEXT,            -- core/pkg/checksum provider ID
  telemetry_catalog_id TEXT,            -- e.g. mhd.mg1.monitor
  UNIQUE (vendor, family)
);

CREATE TABLE vehicles (
  id                 UUID PRIMARY KEY,
  garage_id          UUID NOT NULL,
  ecu_model_id       UUID NOT NULL REFERENCES ecu_models(id),
  vin                TEXT,            -- personal data: garage members only
  make               TEXT NOT NULL,
  model              TEXT NOT NULL,
  year               INTEGER,
  engine             TEXT,            -- N55
  installed_software TEXT,            -- e.g. 75P9EJ0B, as last read
  label              TEXT NOT NULL,   -- what technicians see
  registered_by      UUID NOT NULL,   -- account_id
  registered_at      TIMESTAMPTZ NOT NULL,
  updated_by         UUID NOT NULL,
  updated_at         TIMESTAMPTZ NOT NULL,
  seeded_from        UUID,            -- vehicle_transfers.id when imported
  archived_at        TIMESTAMPTZ,     -- archived: read-only, hidden by default
  archived_by        UUID
);
-- One active vehicle per VIN per garage; archiving frees the VIN.
CREATE UNIQUE INDEX vehicles_active_vin ON vehicles (garage_id, vin)
  WHERE vin IS NOT NULL AND archived_at IS NULL;

CREATE TABLE vehicle_profiles (         -- exactly one per vehicle
  vehicle_id   UUID PRIMARY KEY REFERENCES vehicles(id),
  binding_profile JSONB,                -- core types.VehicleProfile; NULL until attached
  updated_by   UUID NOT NULL,
  updated_at   TIMESTAMPTZ NOT NULL
);

CREATE TABLE blobs (                    -- content-addressed file store index
  sha256     TEXT PRIMARY KEY,
  size       BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL       -- the format is on the iteration
);

CREATE TABLE map_iterations (
  id                UUID PRIMARY KEY,
  vehicle_id        UUID NOT NULL REFERENCES vehicles(id),
  parent_id         UUID REFERENCES map_iterations(id),  -- NULL = stock read
  number            INTEGER NOT NULL,                    -- 1, 2, 3 … per vehicle
  kind              TEXT NOT NULL,                       -- stock, tune, revert
  bin_sha256        TEXT NOT NULL REFERENCES blobs(sha256),
  bin_name          TEXT NOT NULL,                       -- uploaded file name (base name only)
  definition_sha256 TEXT REFERENCES blobs(sha256),
  definition_name   TEXT,
  definition_format TEXT,                                -- xdf, a2l, mapdef
  checksum_provider TEXT,                                -- NULL: no core provider recognised it
  checksum_valid    BOOLEAN,                             -- recorded, never blocks an upload
  checksum_summary  TEXT NOT NULL,                       -- e.g. "10 of 11 … invalid: block-0x60-1-ADD16"
  identified_family TEXT NOT NULL,                       -- core/pkg/identify at upload
  identified_software TEXT[] NOT NULL,
  identified_confidence TEXT NOT NULL,
  notes             TEXT,
  technician_id     UUID,                                -- account_id from token
  imported_transfer UUID,                                -- set when seeded from another garage
  imported_technician TEXT,                              -- display name from the source garage
  created_at        TIMESTAMPTZ NOT NULL,
  UNIQUE (vehicle_id, number),
  CHECK (technician_id IS NOT NULL OR imported_transfer IS NOT NULL)
);

CREATE TABLE live_sessions (
  id               UUID PRIMARY KEY,    -- the telemetry Session.ID, as 32 hex digits on the wire
  vehicle_id       UUID NOT NULL REFERENCES vehicles(id),
  technician_id    UUID,                -- account_id from token
  imported_transfer UUID,               -- set when seeded from another garage
  imported_technician TEXT,
  map_iteration_id UUID REFERENCES map_iterations(id), -- what was flashed, if known
  catalog_id       TEXT NOT NULL,
  catalog_version  INTEGER NOT NULL,
  notes            TEXT NOT NULL,
  device_id        TEXT,                -- the phone that transmitted, pinned by the first reading
  started_at       TIMESTAMPTZ NOT NULL,
  ended_at         TIMESTAMPTZ,
  ended_by         UUID,
  end_reason       TEXT,                -- ended | idle
  last_reading_at  TIMESTAMPTZ,
  reading_count    BIGINT NOT NULL,
  rejected_count   BIGINT NOT NULL,     -- other device, other catalog, invalid values
  CHECK (technician_id IS NOT NULL OR imported_transfer IS NOT NULL)
);

CREATE TABLE live_readings (            -- permanent, never pruned
  session_id  UUID NOT NULL REFERENCES live_sessions(id),
  sequence    BIGINT NOT NULL,
  ts_client   TIMESTAMPTZ NOT NULL,
  ts_received TIMESTAMPTZ NOT NULL,
  values_json JSONB NOT NULL,
  PRIMARY KEY (session_id, sequence)
);
```

BIN and definition bytes go into an object store keyed by SHA-256: a local
volume first, S3-compatible storage later. `blobs` is the index. Uploading the
same stock read twice stores it once. A download checks the hash before it
returns the bytes.

Every query is limited to the garage in the caller's token. A vehicle in
another garage returns 404, not 403.

## How a live session is recorded

1. The technician is logged in on the desktop or phone and picks a registered
   vehicle.
2. The client calls `POST /v1/vehicles/{id}/live-sessions` (needs
   `live.record`). Vehicles creates the row with `technician_id` taken from the
   token, and returns the session ID and the vehicle's catalog.
3. The phone uses that ID as `telemetry.Session.ID` and fills `VehicleClaim`
   from the registry instead of free text. The relay contract does not change.
4. The vehicles ingester subscribes to the relay live feed (`/v1/live`, with
   the relay admin token for now). It stores samples whose session ID matches
   a `live_sessions` row into `live_readings`. The `(session_id, sequence)`
   key makes the stores idempotent. The live feed's connect-time backfill is
   only 50 samples, so after every (re)connect the ingester also pages each
   recent session's retained samples from `GET /v1/sessions/{id}/samples`.
   An outage shorter than the relay's retention (30 min) loses nothing. The
   first reading pins the session's device; readings from another device or
   catalog are refused and counted.
5. `POST …/live-sessions/{id}/end`, or an idle timeout, sets `ended_at`.

## Vehicle history transfer between garages (federated)

Each garage runs its own FreeBeamer servers at its own public URL. When a car
moves from Garage A to Garage B, B asks A for the car's history using the VIN
and A's server URL. Nothing leaves A until a person at A approves that
specific request. There is no auto-approval. Once A approves, A sends back a
signed history bundle, and B **seeds** a new vehicle from it. Approving only
sends the car's history. It does not archive, lock or change anything at A,
and A's vehicle and records stay exactly as they were.

### Server identity

- Each deployment has an Ed25519 server key, mounted into the vehicles service
  as a secret. The garage service publishes the public half at
  `GET /.well-known/freebeamer`:
  `{server_url, garage_name, keys: [{id, ed25519_public_key}], federation_api,
  transfers: "accepting" | "disabled"}`.
- Every server-to-server call is signed with RFC 9421 HTTP Message Signatures
  (`ed25519`). The signature covers method, path, `content-digest`, `date` and
  a nonce. Calls more than 5 minutes off, or reusing a nonce, are refused.
- `federation_peers` pins each peer's key on first contact (trust on first
  use). A key change is refused until a manager approves it, unless the
  pinned key endorsed it.
- Rotating a key: `freebeamer-vehicles federation-key rotate` signs the new
  key with the old one. The garage service publishes these `endorsements`,
  and peers follow the chain from their pinned key without a manager.
  Manifests are signed when served, so bundles approved before a rotation
  stay valid.
- Peer URLs must be `https`. They may not resolve to loopback, private or
  link-local addresses unless they are on an allowlist. Otherwise a typed URL
  could be used to probe the garage's internal network.

### Turning incoming requests off

A garage can refuse all incoming transfer requests. This is a garage setting,
`incoming_transfers_enabled`, owned by the garage service and changed through
`PUT /v1/garage/settings`, which needs `garage.manage`. It is on by default.
Each change is recorded with who made it and when.

While it is off:
- `POST /federation/v1/transfer-requests` answers `403
  {"error": "transfers_disabled"}` before it reads the body. Nothing is
  stored, and B's technician sees the reason at once instead of waiting 14
  days. This tells B only the garage's policy, never whether a VIN exists.
- `/.well-known/freebeamer` shows `transfers: "disabled"`, so B's server can
  refuse before it sends anything.
- Requests that were already pending stay in A's inbox and can still be
  approved or declined by hand. Bundles already approved stay downloadable
  until they expire. Turning the setting off stops new requests; it doesn't
  undo decisions.

The vehicles service reads the setting from the garage service and caches it
for at most 30 seconds. Turning transfers off takes effect within that time.

To refuse only certain garages, block those peers instead (see "Tables").

### Flow

```
Garage B (requester)                         Garage A (holder)
────────────────────                         ─────────────────
technician: POST /v1/transfers
  {vin, source_server_url, message}
  → fetch A/.well-known, pin key
  → signed POST /federation/v1/transfer-requests ──▶ 403 if A has transfers turned off;
                                                    otherwise stored, and always 202,
                                                    whether or not the VIN exists
                                                    manager sees it in the inbox only if
                                                    the VIN matches one of A's vehicles
                                                    POST /v1/transfers/{id}/approve {scope}
                                                    → build manifest + blobs, sign manifest
  incoming decision  ◀── signed POST /federation/v1/transfer-requests/{id}/decision
                         {status: approved, bundle_expires_at}   (or declined)
technician: POST /v1/vehicles/seed {transfer_id}
  → signed GET  /federation/v1/bundles/{id}/manifest ──▶
  → signed GET  /federation/v1/bundles/{id}/blobs/{sha256} (each file)
  → verify manifest signature and every SHA-256
  → create vehicle + profile + iterations + sessions/readings in one transaction
  ← 201 {vehicle_id}
```

A request A cannot match, or does not answer within 14 days, is answered
`declined`. B is never told whether the VIN exists at A, so the endpoint can't
be used to find out which garage has worked on a given car.

### Endpoints

Client-facing (account token):

| Method and path | Side | Right | Purpose |
|---|---|---|---|
| `POST /v1/transfers` | B | `vehicles.transfer` | Send a request: `{vin, source_server_url, message}` |
| `GET /v1/transfers?direction=in\|out` | both | `vehicles.read` | Inbox / outbox with status |
| `POST /v1/transfers/{id}/approve` | A | `vehicles.transfer.approve` | `{scope: {profile, maps, definitions, readings}}` |
| `POST /v1/transfers/{id}/decline` | A | `vehicles.transfer.approve` | Decline |
| `POST /v1/vehicles/seed` | B | `vehicles.transfer` | `{transfer_id}`: download, verify, create the vehicle |
| `PUT /v1/garage/settings` | A | `garage.manage` | `{incoming_transfers_enabled: false}` turns incoming requests off (garage service) |
| `POST /v1/federation/peers/{url}/block` | A | `garage.manage` | Refuse one garage only |

Federation (server signature; account tokens are never accepted here):

| Method and path | Served by | Purpose |
|---|---|---|
| `GET /.well-known/freebeamer` | both | Server identity and public keys |
| `POST /federation/v1/transfer-requests` | A | Receive a request; `403 transfers_disabled` while A has transfers turned off |
| `POST /federation/v1/transfer-requests/{id}/decision` | B | Receive approve/decline |
| `GET /federation/v1/bundles/{id}/manifest` | A | Signed manifest; only for the requesting server, until it expires |
| `GET /federation/v1/bundles/{id}/blobs/{sha256}` | A | One file listed in that manifest |

### History bundle

The manifest (`format: freebeamer-vehicle-history`, `version: 1`) is JSON,
signed with A's server key as a detached signature over its exact bytes. It
contains:

- `vehicle`: VIN, make, model, year, engine, installed software and ECU model
  (vendor + family)
- `profile`
- `iterations`: number, parent number, kind, BIN/definition SHA-256, checksum
  result, notes, technician display name, created_at
- `sessions`: catalog, times and technician display name, with readings as one
  NDJSON blob per session, referenced by SHA-256

Only what the approved scope includes is listed. Customer details and
technician account IDs and emails are never included.

### Seeding at B

- The ECU model is matched on (vendor, family), and created if B lacks it.
- Iteration numbers are kept, and B's own new iterations continue after them.
  Imported rows carry `imported_transfer` and `imported_technician`, and
  `technician_id` stays empty, so imported work is never credited to a B
  account.
- `vehicles.seeded_from` points at the transfer. Seeding a transfer twice is
  refused. If B already has that VIN, seeding is refused until that vehicle is
  archived.
- Limits are enforced before downloading: number of blobs, size of each and
  total size.

### Tables (vehicles service)

```sql
CREATE TABLE federation_peers (
  server_url   TEXT PRIMARY KEY,
  key_id       TEXT NOT NULL,
  public_key   BYTEA NOT NULL,
  garage_name  TEXT NOT NULL,
  first_seen   TIMESTAMPTZ NOT NULL,
  last_seen    TIMESTAMPTZ NOT NULL,
  blocked_at   TIMESTAMPTZ
);

CREATE TABLE vehicle_transfers (
  id                UUID PRIMARY KEY,      -- same ID on both servers
  direction         TEXT NOT NULL,         -- in (we hold it) | out (we asked)
  peer_server_url   TEXT NOT NULL REFERENCES federation_peers(server_url),
  vin               TEXT NOT NULL,
  message           TEXT,
  requested_by      UUID,                  -- out: our account
  requester_name    TEXT,                  -- in: as the peer stated it
  status            TEXT NOT NULL,         -- sent|pending|approved|declined|expired|seeded
  vehicle_id        UUID REFERENCES vehicles(id), -- in: matched; out: seeded
  scope_json        JSONB,
  manifest_sha256   TEXT REFERENCES blobs(sha256),
  decided_by        UUID,
  bundle_expires_at TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL,
  decided_at        TIMESTAMPTZ,
  seeded_at         TIMESTAMPTZ
);
CREATE INDEX ON vehicle_transfers (direction, status);
```

Incoming requests are rate-limited per peer. A peer can be blocked.

## Rollout phases

1. **accounts:** module, migrations, register/login/refresh/logout, memberships,
   roles and rights, token signing, and a public-key endpoint.
   Done: see the accounts README. Tokens are EdDSA JWTs; public keys are at
   `/.well-known/jwks.json`. Sign-in moved to freebeamer/auth (accounts#1):
   accounts holds no passwords and exchanges auth sessions for access
   tokens. Postgres and accounts run from `accounts/deploy/docker-compose.yml`
   on the `freebeamer` Docker network.
2. **garage:** garages and devices, gated by rights.
   Done: see `garage/README.md`. Garages are created by the operator with
   `freebeamer-garage garage create --owner-id <auth tuner ID>`, which makes
   that person the first owner through a new accounts internal API (second port, shared
   secret, refuses garages that already have members). Settings include
   `incoming_transfers_enabled` with a change log. The vehicles service
   will read settings from `GET /internal/v1/garages/{id}/settings`.
   `/.well-known/freebeamer` moves to phase 7, where the federation key
   it publishes is created.
3. **vehicles registry:** ECU models (seeded with Bosch MEVD17.2.6), vehicles,
   profiles.
4. **map iterations:** blob store, upload/download, iteration history, and the
   checksum result recorded on upload via `core/pkg/checksum`.
5. **live sessions:** session API, relay feed ingester, permanent readings,
   history queries.
6. **clients and relay:** desktop and mobile login, vehicle picker, "save
   iteration" on Save As, and relay pairing authorized by an account with
   `devices.pair` instead of the admin token.
   Done:
   - **Discovery:** `/.well-known/freebeamer` came forward from phase 7.
     The garage service publishes `{"freebeamer":1,"services":{…}}` with the
     public auth, accounts, garage, vehicles and relay URLs; phase 7 adds the
     federation key to it.
   - **Clients:** both sign in through it and keep only the auth session
     token. They renew garage access tokens near expiry.
   - **Desktop:** Save As also uploads the BIN and the definition file as
     the selected vehicle's next iteration.
   - **Mobile:** streams with the `telemetry_session` from
     `POST …/live-sessions` while a vehicle is selected.
   - **Relay:** it accepts access tokens of its garage
     (`--accounts-jwks-url`, `--garage-id`): `live.read` for the live feed,
     catalog, clients and samples, and `devices.pair` for pairing links.
     Logs stay admin-only, and the admin token keeps working.
7. **history transfer:** server identity and `/.well-known/freebeamer`, signed
   federation calls, transfer requests and approvals, bundles, and
   `POST /v1/vehicles/seed`. Tested with two full deployments talking to each
   other.
   Done (see "Vehicle history transfer" in the vehicles README). Choices
   made while building it:
   - **One garage per deployment:** a deployment federates for one garage
     (`--federation-garage-id`). Transfer endpoints refuse members of
     other garages on the same server.
   - **Identity:** `server_url` is the public garage URL and
     `federation_api` the public vehicles URL. The key ID is the first 16
     hex digits of the key's SHA-256.
   - **Signed components:** `@method`, `@authority`, `@path`,
     `content-digest`, `date` and a `freebeamer-server` header naming the
     signer, plus the nonce parameter.
   - **Peer endpoints:** blocking and accepting a changed key are
     `POST /v1/federation/peers/{block,unblock,accept-key}` with
     `{server_url}` in the body.
   - **Readings:** only ended sessions with readings are sent, one NDJSON
     file per session.
   - **Seeding:** B re-runs identification and checksum verification on
     every imported BIN rather than trusting A's result.
   - **Expiry and limits:** bundles expire after 7 days. Requests are
     limited to 30 an hour per peer. Seeding is limited to 5000 files,
     1 GiB per file and 8 GiB in all.
   - **Technician names:** iterations and live sessions now keep the
     technician's name, because bundles name technicians, never accounts.
     Work recorded before this has no name.
   - **Testing:** done in-process (two deployments in one test) and with
     the real binaries as two deployments on one machine. That run moved a
     real N55 history: 3 iterations, 1 session and 81 readings.

Each phase ships with store tests against a real database, and with handler
tests that cover the rights and cross-garage checks.

## Open decisions

- **Transfer screens on the phone:** the desktop has a Transfers view; the
  phone has none, and may not need one.
- **Vehicles ingester credential:** the ingester still reads the relay
  with the admin token, and should get a read-only credential.

- **Customers:** whether vehicle owners and contact details are in scope, and
  which service owns them (probably garage).
