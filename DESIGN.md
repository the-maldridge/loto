# loto: a lock-out/tag-out service

A service through which humans and machines control access to machines,
in the tradition of industrial lockout/tagout: energy sources are
isolated, a tag states who holds the lock and why, and nothing impactful
happens while the tag is on.

Status: design in progress. Sections marked OPEN are undecided.

## 1. Domain model

- **Machine** — the unit of access control. Identified by a stable
  name. Carries labels used by the rule layer. Tens of thousands
  exist.
- **Scope** — a named set of machines that share a blast radius or a
  capacity (app_servers, app_backend, app_prod...). Membership is
  rule-based: a machine can belong to any number of scopes at once.
  Scopes carry limits on how much write work may be in flight across
  their membership. There is one concept here; "failure domain" and
  "resource pool" are the same thing, and loto calls it a scope.
- **Lock** — held against a machine by one holder (human session or
  machine credential). Carries a mode, a work class, a reason, and
  lifecycle state. A lock charges against every scope its machine
  belongs to. Releasing a lock releases everything it held.
- **Lock mode** — every lock is one of three modes:
  - **read** — advisory. Observers tag along; reads coexist with
    everything, including writes.
  - **write** — mutually exclusive against other write locks on the
    same machine, but takes fine with read locks active.
  - **write-exclusive** — takes only when the machine holds *no*
    other locks of any mode, and admits nothing while held. This is
    the mode for work that needs genuinely exclusive access.
- **Work class** — a label on a write lock saying what kind of
  impacting work it is (maintenance, firmware, decommission...). One
  global registry for the whole fleet. A class lock always counts
  against a scope's total write limit, and a scope may set a stricter
  sub-limit for that class (e.g. "at most 2 firmware locks at once")
  enforced inside that limit. Read locks carry no class.
- **Scope limit** — a cap on in-flight locks over a scope's
  membership: a total write limit, per-class write sub-limits, and/or
  read limits. Each limit is expressed either as an **absolute count**
  or a **percentage** of the scope's current machine population.
- **Lock event** — append-only audit trail of every state change.

Decided:

- Lock semantics are mode-based (write vs read), not generic
  exclusive/shared.
- Machine-held locks require a TTL and renewals; human-held locks do
  not expire and live until released. A machine that vanishes without
  renewing loses its locks automatically, which is the correct default
  for a tag that a broken limb can no longer remove.
- Work classes decorate write locks only. A class never exempts a lock
  from the write limit; a class may add a stricter sub-limit on top.
- One concept, scope: failure domains and resource pools are the same
  mechanism. Limits are absolute counts or percentages.
- Read locks are advisory; a write lock takes with reads active.
  Exclusivity that matters is modeled explicitly as write-exclusive.
- Relabeling a machine can leave historic locks violating a scope
  limit. This is expected and tolerated: held locks are never evicted,
  new locks are refused until the violation clears.

Decided:

- A scope whose selectors match zero machines **refuses** locks. An
  empty match is a genuine misconfiguration (a typo'd selector), and
  silently locking into a scope with no policy protection is the
  dangerous outcome.
- Class sub-limits live **per scope**: each scope states its own
  per-class write caps, and the global registry only answers "does
  this class exist?". Scope policy is complete inside the scope, so
  numbers can differ where fleets differ, and terraform scope
  resources are self-describing.

## 2. Acquisition flow

1. Client (human via UI/CLI, machine via API) requests a lock on a set
   of machines, declaring mode, work class, reason, and (for machine
   holders) a TTL.
2. The engine resolves each machine's scopes through the rule layer,
   inside one transaction.
3. Mode compatibility is checked per machine (write-exclusive against
   an empty machine; write against other writes), then every limit of
   every touched scope is evaluated against in-flight locks; locks are
   inserted atomically or not at all.
4. Holders renew or release; expiry reverts locks to unheld and emits
   events either way.

Concurrency is enforced in the database (row locks on scope state,
one transaction per request), never in process memory, so any number
of replicas behave identically.

On PostgreSQL, running at read committed, an acquisition locks its
machine rows and then the rows of every scope they belong to, each in
id order; renewal and release lock the machine row. Configuration
writes take an exclusive advisory lock that acquisitions share, because
the membership cache spans the fleet and rows not yet inserted cannot
be row locked. SQLite serializes write transactions and needs none of
this.

Decided: acquisition across a multi-machine request is
all-or-nothing. One transaction; any limit violation fails the entire
request and leaves no partial state.

Refusals are aggregated, not short-circuited: the engine evaluates
every machine and every touched scope even after the first failure,
and a refused request reports *every* check that failed in one error —
the scope, the limit or mode violated, the numbers involved, and for
write-exclusive the blocking holders (naming `LOTO:RELEASE-ANY` as the
path through). An operator mid-incident should learn everything wrong
in one round trip, not discover violations one refusal at a time.

### Forced acquisition

In an incident, a human may need to seize machines regardless of rule
state to stop automation. Forced acquisition is a separate path:

- Gated on its own permission (`LOTO:FORCE`), humans only; machine
  credentials can never force.
- A reason is mandatory, and the event log records it as a first-class
  forced event, distinct from an ordinary acquisition.
- It skips scope limits and mode compatibility: the lock is taken even
  when rules or other holders would refuse it.

Decided: a force take cancels (invalidates) the locks it overrides —
bolt cutters. Only locks that genuinely conflict with the request are
cancelled (a force write leaves read locks alone, since reads coexist
with writes). Cancellation events name both the canceller and the
force reason, so the audit trail reads as a procedure. Holders learn
they no longer hold the machine on their next call or renewal.

Future work: a four-eyes (two-person) requirement for forced
acquisition. Not in v1; the audit log is the accountability mechanism.

### Canonical workflow: self-reboot

The flagship host-local automation: a host reboots itself.

1. The agent authenticates with its host certificate.
2. It acquires a **write-exclusive** lock on *itself*, with a TTL
   covering the expected reboot window and a reason naming the
   reboot. Write-exclusive keeps other automation's locks — read and
   write — out while the machine is away.
3. The host reboots. The lock holds until the TTL expires or the
   agent releases it.
4. On successful boot the agent releases the lock so monitoring and
   automation resume. If the reboot fails and the agent never
   returns, the TTL expires the lock and the reaper cleans up.

Note that these locks count against scope limits like any other: a
bad patch rollout that reboots ten thousand hosts at once runs into
the write budget of whatever scopes those hosts sit in, and the
excess is refused. Scope limits double as reboot-storm throttles.

The health check for a scope answers one question: is it safe to take
this machine down now. A problem that a reboot would clear is left to
a person; automation never overrides the refusal to get there.

`contrib/` carries this workflow as systemd units around the `loto`
command, with no scripts. The agent keeps no lock ID across the
reboot, so it releases by machine and exact reason.

### Ansible

`contrib/ansible` is a strategy plugin that locks the hosts a play
changes, so a person running ansible holds human locks on exactly what
they are changing. It locks at the controller, not at the hosts: only
the controller knows what the run is for and which hosts it will
touch, and only there can a refusal stop work before a host changes.

Under `host_pinned`, the mode for runs of thousands of hosts, each
host is admitted through loto as it starts and released as it
finishes. A refusal makes the host wait and ask again, so a scope's
limits become the concurrency of the run, as they do for reboots. This
needs the CLI to say whether waiting can help, so a refused lock exits
3 when it might and 4 when it cannot (an unknown machine, a host
locking another), and 1 for everything else. A lock that fails for
any other reason fails a write run closed. Under `linear`, which runs
hosts in lockstep and cannot wait on one, the batch is locked
all-or-nothing instead. A `--check` run takes read locks and goes on
without them if loto cannot be reached. There is no skip switch, since
the stock strategy is the same bypass.

A strategy plugin was chosen over a callback because only a strategy
can refuse to start work. It relies on a few private parts of
Ansible's scheduler, so a tripwire refuses to queue a task on a host
that was not admitted, and the end-to-end test runs against every
ansible-core from 2.16. ansible-core 2.22 deprecates third-party
strategy plugins with no replacement planned, so this will need
rework when that is removed.

## 3. Lock lifecycle

A lock's row exists only while the lock exists. The terminal
transitions — release, expiry, force-cancel — **delete** the row, so
`locks` is a live-state table whose size tracks locks in flight, not a
warehouse that grows without bound. Row presence *is* the lock; there
is no state column to drift out of agreement.

History lives in the append-only `lock_events` table: every transition
appends an event, and "who held this machine last week" is answered
from events, not from locks. Force-cancel events carry a snapshot of
each cancelled lock (holder, mode, class), so the audit trail records
what was cut even though the row is gone.

`lock_events` is the table that grows, and it grows append-only:
indexed on (machine_id, at) and (lock_id), never updated. The v1
position is a **retention horizon**: events older than the horizon
(everything else about loto, so loto does not try to be a warehouse)
are deleted by the same periodic sweep that reaps expired locks. The
horizon is configuration; archiving old events to an external store
(webapp's blob layer is the natural destination) is future work, and
the design assumes it: events are self-contained, correlated by
lock_id, and never rewritten.

Held-ness of a TTL lock is derived, not stored: a row counts only
while `expires_at IS NULL OR expires_at > now`. Expiry is therefore
correct the instant a TTL passes, even if the server was down; the
reaper is a periodic sweep that deletes expired rows and writes their
expiry events — pure bookkeeping that may lag arbitrarily without
changing acquisition semantics.

Stored times are UTC. SQLite compares them as text, so mixed offsets
(a DST change, or a change of server timezone) would misorder expiry.
Startup rewrites any older lock rows to UTC.

Renewal extends `expires_at` and is valid only while the lock is still
held; renewing an expired lock fails and the machine must re-acquire,
re-passing every rule. No grace window: a machine that missed a
renewal is exactly the broken-limb case where re-acquiring is the safe
behavior.

```
locks:        id, machine_id, holder (normalized identity),
              holder_kind (human|machine), mode, work_class?,
              reason, acquired_at, updated_at, expires_at?
lock_events:  id, lock_id?, machine_id, action (acquired|renewed|
              released|expired|cancelled|force_cancelled), actor,
              at, detail
```

Per-machine write exclusivity is enforced in the acquire transaction
against the machine row, and the write/write-exclusive and
read/write compatibility rules from §1 are checked there too.

## 4. Rule layer and configuration

Membership rules map machines to scopes, evaluated at lock time
against machine labels.

Decided:

- Rules are label selectors only (k8s-style matchLabels and
  matchExpressions over machine labels). No expression language.
- The membership interface stays open toward a hybrid future:
  selectors as the general mechanism with an optional layer of
  explicit, enumerable per-machine overrides added later. Overrides
  will only *add* membership, never subtract it; removal is an
  explicit, audited quarantine state on the machine.
- Membership semantics are union: a machine belongs to every scope
  whose rules match it. No first-match ordering.
- Scope membership is **materialized** in a `scope_members` table,
  rebuilt transactionally whenever a machine's labels change or a
  scope's selectors are edited — both rare admin operations. A label
  change rewrites only that machine's rows; a selector edit rewrites
  only that scope's. The lock
  path then costs joins and counts over in-flight locks, never a walk
  of the fleet, and percentage limits are a plain count of members.
  Selectors still *define* membership; only evaluation is cached, and
  the cache is rebuilt exactly when its inputs change.

Decided:

- A scope whose selectors match zero machines **refuses** locks. An
  empty match is a genuine misconfiguration (a typo'd selector), and
  silently locking into a scope with no policy protection is the
  dangerous outcome.

### Configuration management

Decided:

- Everything lives in the database: machines, scopes, selectors,
  limits, work classes. No config files.
- Every configuration object is exposed through first-class API
  endpoints (create, update, delete), guarded exactly like the UI, so
  a future terraform provider can drive the entire system as a gitops
  workflow.
- All configuration changes are guarded behind a distinct
  `LOTO:CONFIG` permission, separate from day-to-day machine
  management. The separation exists so automation can be given
  config-only access: a pipeline or a terraform run holds
  `LOTO:CONFIG` and nothing else — it can reshape policy but cannot
  acquire locks or manage machines.
- API writes are upserts by name, as a declarative client expects.
  The UI's "new" forms only create, and refuse a name already in use.
- The UI form edits only selectors it can express faithfully. Others
  (match expressions, or labels containing the form's punctuation) are
  shown read-only and preserved across edits.
- Configuration edits never evict held locks. An edit may change the
  posture of held locks — relabeling machines out of a scope,
  lowering a limit, deleting a scope — and resulting violations float
  until released, per §1.
- Because posture changes can arrive silently, **every configuration
  write computes its impact before committing**: the proposed
  configuration is evaluated against currently held locks and the
  response reports the delta (e.g. "this edit would take app_prod
  write locks from 12/10 to 14/10, creating 2 new violations"). The
  UI surfaces this within the editing transaction and requires
  confirmation; the terraform path gets the same analysis at plan
  time.
- Configuration changes are audited append-only — actor, object,
  before/after, timestamp — the same pattern as lock events.

## 5. External checks

A scope may register **external checks**: questions put to an outside
system before loto is allowed to proceed with work on a machine in
that scope. The checker decides from the machine's **entire label
set** plus context which checks apply to it, which is why the payload
carries labels rather than a name loto hopes the checker recognizes.

Structure:

- A scope carries zero or more check references (checker + params),
  managed under `LOTO:CONFIG` like every other scope property.
- The checker contract is a Go interface in v1 with a webhook
  implementation: loto POSTs `{machine (name + full labels), scope,
  decision}` and reads back `{allow, reason, retry_after?}`. Batched
  per acquisition request, so ten thousand self-reboots are not ten
  thousand round trips unless the checker asks for it.
- Checks run on the **acquisition path only**, before the acquire
  transaction opens. A conflict joins the aggregated refusal report
  alongside limit violations. The HTTP call happens *outside* the
  transaction — row locks are never held across the network — and the
  transaction still re-checks every invariant it owns.
- Expiry and release never consult external systems. Held-ness stays
  derived from the clock; nothing external can hold a lock open or
  keep one alive.
- **Fail-closed**: if a scope defines a check and the checker is
  unreachable or times out, the acquisition is refused. The refusal
  report names the checker as the source, so operators can tell a
  monitoring outage from a violated limit.

The enforcement story for a failed reboot is therefore pull-based:
the TTL lock expires on schedule, and the machine stays out of
service because every subsequent acquisition attempt re-asks the
outside system, which keeps answering conflict until the machine is
sound again. loto itself learns nothing at expiry; detection is the
external system's job, and the acquisition gate is where its answer
bites.

## 6. Layout

One binary built on cobra: `loto serve` runs the service, and the
other subcommands are an API client, so the whole system reads as a
series of instructions.

```
loto/
├── .github/workflows/   ci.yml (checks) and release.yml (tagged releases)
├── Dockerfile           static musl build, final image FROM scratch
├── contrib/             systemd units for hosts that reboot under a lock,
│                        and an ansible strategy plugin that locks batches
├── DESIGN.md            this document
├── AGENTS.md            agent onboarding, tasks, commands
├── go.mod               module github.com/the-maldridge/loto
├── model.go             package loto: gorm models — Machine, Scope,
│                        ScopeMember, Lock, LockEvent, WorkClass,
│                        limits, selectors
├── selector.go          package loto: label-selector matching
│                        (methods on SelectorList live here because
│                        Go forbids methods on non-local types)
├── cmd/                 cobra commands
│   ├── root.go          global flags: --server, --token
│   ├── serve.go         loto serve: webapp wiring, reaper, Run
│   ├── lock.go          loto lock/unlock/renew: API client calls
│   ├── status.go        loto status/events: what is locked, by whom
│   └── loto/
│       └── main.go      entry point: cmd.Execute()
├── api/                 wire types shared by server and client
├── client/              the CLI's JSON client, refusals included
├── core/                the lock engine, framework-free
│   ├── engine.go        transactional acquire / renew / release
│   ├── limits.go        scope limit evaluation
│   └── checks.go        external webhook checks, fail-closed
├── rules/               membership materialization and rebuilds
├── internal/txn/        transaction and locking rules
├── internal/pgtest/     throwaway PostgreSQL schemas for tests
└── server/              webapp wiring and handlers
    ├── server.go        application construction, permissions,
    │                    bootstrap account, route registration
    ├── tokens.go        apitoken file format for machine tokens
    ├── api.go           lock operations: JSON for CLI and machines
    ├── config.go        configuration CRUD, guarded by LOTO:CONFIG
    ├── impact.go        plan-time impact preview, writes nothing
    ├── ui.go            HTML UI for humans: nav, login, home
    ├── ui_locks.go      status board, acquire, release, events
    ├── ui_config.go     machines / scopes / classes configuration,
    │                    each write confirmed against its impact
    └── p2/              Bulma templates: dashboard, acquire, events,
                         and the configuration pages
```

### Releases

Pushing a `v*` tag runs the CI checks, then publishes a multi-arch
(amd64, arm64) image to GHCR and a GitHub release holding the same
binaries and a `SHA256SUMS` file. The SQLite driver is cgo, so the
binary is linked statically against musl in an Alpine build stage and
the image is `FROM scratch`: the binary, a CA bundle for outbound TLS
(checkers, LDAP), and a `/data` volume for the SQLite file. Each
architecture builds on a native runner, because emulating arm64 makes
a cgo compile impractically slow. The image sets no `USER`, so the
runner chooses the uid, and `/data` is world-writable (sticky) to
allow for that. Point `LOTO_DB_DSN` and `LOTO_DB_DRIVER` at
PostgreSQL to leave SQLite.
Tags `X.Y.Z`, `X.Y` and (outside 0.x) `X` are published; `latest`
follows only non-prerelease tags.

## 7. Authentication and authorization

- Humans: webapp sessions (password or a directory mechanism).
  Setting `AUTHWARE_LDAP_URL` adds authware's LDAP backend behind the
  local accounts, which stay as the way in when the directory is down.
  Directory groups hold loto permissions once granted them on the
  access control screen. Grants are keyed by identity, so a directory
  user and a local account of the same name are one principal.
- A host that fails validation after a reboot may release its lock.
  Further work is held back by the external check refusing it, not by
  the lock.
- loto sets no password requirements of its own; it keeps the
  framework's defaults.
- A request's holder kind follows its credential: a bearer token or
  client certificate is a machine, a session or password a human.
- Machines: client certificates, per webapp auth. The target
  environment already runs certificate infrastructure with unique
  identities per host, so host agents present their host cert and the
  credential *is* the machine's identity. A host may target only the
  machine it is.
- Service automations that lock many machines present a bearer token.
- The CLI signs a person in with `--user` (or `LOTO_USER`), sending
  HTTP Basic on every request, so it works through every password
  backend, LDAP included, and makes a human holder. The password
  comes from `LOTO_PASSWORD`, `--password-file`, or a prompt on the
  terminal, never a flag. Whether the transport is encrypted is the
  operator's choice (a server on a WireGuard interface may reasonably
  not use TLS), so the CLI sends the password over whatever URL it is
  given. Basic was chosen over a stored session because a session
  expires (an hour by default) while a human lock does not: a run
  that outlived its session could never release its own lock.
- Accounts, groups, and tokens are managed on the framework's access
  control screen at `/ui/admin/`, which requires `CORE:ADMIN`. The
  bootstrap account holds it.
- Permissions (`MODULE:GRANT` groups), first cut:
  - `LOTO:LOCK` acquire/renew/release own locks
  - `LOTO:RELEASE-ANY` release any lock (break-glass)
  - `LOTO:FORCE` forced acquisition during incidents (humans only)
  - `LOTO:ADMIN` manage machines: labels, quarantine
  - `LOTO:CONFIG` manage scopes, selectors, limits, work classes;
    grantable to automation alone (config-only access)
  - `LOTO:AUDIT` read the event log

### Host certificates

Certificate authentication is on when `LOTO_CERT_DOMAINS` lists the
domains hosts are named in, and the listener verifies client
certificates (`LOTO_TLS_CERT`, `LOTO_TLS_KEY`, `LOTO_TLS_CLIENT_CA`,
`LOTO_TLS_CLIENT_AUTH=verify-if-given`, which still admits browsers).
loto terminates TLS itself: behind a TLS-terminating proxy no
certificate arrives.

- A host's certificate carries the DNS name
  `<host><suffix>.<domain>`, where the suffix is
  `LOTO_CERT_HOST_SUFFIX` and empty unless set. Short names are unique across the domains, so the machine is
  `<host>`, in lower case, and its machine record must be too.
- The holder is `host:<host>`, apart from any account named like it.
- Any certificate from the configured authority that fits the
  convention holds `LOTO:LOCK`, so that authority should issue only to
  hosts trusted to lock.
- A host may lock only itself, and releases only its own locks,
  whatever else it has been granted. It can read every lock.
- Automation that locks many machines uses a bearer token.
- loto does no revocation checking; short-lived certificates bound the
  exposure of a stolen key.

## 8. Open questions

See OPEN markers above; as decisions land they move into the body and
this list shrinks.