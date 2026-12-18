# loto

A lock-out/tag-out service for fleets. Humans and machines take locks on
machines before doing anything impactful, scopes limit how much of that work
may be in flight at once, and every state change is audited.

> [!IMPORTANT]
> ## AI-generated code
>
> This was developed with extensive use of LLM tooling.  I've been
> bouncing this idea around for many years now, and the design has
> been discussed on many a late-night walk with engineers I trust.
> You should still eyeball any code that runs in prod and follow
> reasonable practices of testing this in a staging environment first.
> Usual rules apply of not doing anything dumb as root, you've been
> warned.

## What it does

- **Machines** are the unit of access control. **Scopes** are named sets of
  machines (a failure domain, a capacity pool) chosen by label selectors, and a
  machine can be in many scopes at once.
- A **lock** is held against a machine in one of three modes: `read`
  (advisory), `write` (exclusive against other writes), or `write_exclusive`
  (takes only when the machine holds no other lock, and admits nothing while
  held).
- **Scope limits** cap in-flight write work across a scope's members, as a
  count or a percentage, with optional per-work-class sub-limits.
- **Acquisition is all-or-nothing and refusals are aggregated**: locking
  several machines either takes every lock or none, and a refusal lists every
  check that failed rather than the first one.
- **External checks** let a webhook (a health service, say) veto a
  lock. They fail closed.  Useful when the machine thinks its healthy
  but monitoring disagrees.
- Machine-held locks need a TTL and expire if the machine stops renewing.
  Human-held locks live until released.
- Every acquire, renew, release and expiry is recorded in an append-only
  audit log.

## Use case: machines that reboot themselves safely

> [!TIP]
> This is the workflow loto is built around, and it is the one that has been
> tested end to end with the units in [`contrib/`](contrib).

After an unattended upgrade installs a new kernel, Debian and Ubuntu write
`/run/reboot-required`. With the units in `contrib/`, a host then:

1. takes a `write_exclusive` lock on **itself**, with a TTL covering the reboot
   and a reason naming it;
2. if loto refuses (a scope limit is reached, or the external health check
   says no), waits five minutes and asks again, for as long as it takes;
3. reboots with `systemctl reboot` once the lock is held;
4. releases the lock after boot, once `/run/reboot-required` is gone.

Because every host asks through loto, scope limits become reboot-storm
throttles: a patch rollout that wants to reboot ten thousand hosts at once runs
into the write budget of whatever scopes those hosts sit in, and the excess
waits its turn. The health service behind the check answers one question, "is
it safe to take this machine down right now", and anything a reboot would
merely clear is left to a person. Hosts authenticate with their own
certificates and can lock only themselves. If a host never comes back, its TTL
expires and the lock goes with it.

The whole thing is systemd units and one `loto` command, with no shell
scripts: a path unit, a oneshot service that locks and reboots, and a oneshot
service that releases.

**How it was tested:** a Debian trixie VM (systemd 257) with real reboots,
against a real loto server over TLS and a stand-in health service. It passed 23
checks, covering refusals being paced and retried, a failed reboot releasing
and re-acquiring the lock, the lock being held while the host is down, release
retrying while the server is unreachable, unrelated locks being left alone, and
the audit trail. The one thing not exercised is `unattended-upgrades` itself:
the reboot flag was created by hand.

See [`contrib/README.md`](contrib/README.md) for installation and requirements.
In particular, turn off `Unattended-Upgrade::Automatic-Reboot`, or the host
will reboot without asking.

## Quick start

Run the server in a container (SQLite, data in `/data`):

```sh
docker run -d --name loto -p 8080:8080 -v loto-data:/data \
  -e LOTO_COOKIE_SECURE=false \
  -e LOTO_BOOTSTRAP_IDENTITY=admin \
  -e LOTO_BOOTSTRAP_PASSWORD='choose-something-long' \
  ghcr.io/the-maldridge/loto:latest serve
```

`LOTO_COOKIE_SECURE=false` is only for trying it over plain HTTP; in
production put TLS in front of it. The bootstrap account holds the admin
permissions, and the access control screen is at `/ui/admin/`.

Or build and run from source (Go 1.26, and a C compiler for SQLite):

```sh
CGO_ENABLED=1 go build -o loto ./cmd/loto
LOTO_COOKIE_SECURE=false LOTO_BOOTSTRAP_IDENTITY=admin \
  LOTO_BOOTSTRAP_PASSWORD='choose-something-long' ./loto serve
```

The same binary is the client:

```sh
loto --server https://loto.example.com --token "$TOKEN" \
  lock web01 web02 --mode write --class maintenance \
  --ttl 30m --reason "kernel update"
loto status
loto events
loto unlock <lock-id>
```

Automation signs in with a token and holds machine locks, which need a
TTL. A person signs in with `--user alice` (the password comes from a
prompt, `LOTO_PASSWORD` or `--password-file`; it is sent on every
request, so use TLS or a network you trust) and holds
human locks, which have no TTL and live until released.

`loto lock --help` lists the rest. Run `loto serve --help` for the
environment variables the server reads.

## Authentication

- **People** sign in through the web UI with a local account, or with LDAP when
  `AUTHWARE_LDAP_URL` is set.
- **Hosts** present their client certificate. A host's identity is derived from
  its certificate name and a host can lock only the machine it is. The naming
  convention is configurable with `LOTO_CERT_DOMAINS` and
  `LOTO_CERT_HOST_SUFFIX`.
- **Automation** that locks many machines uses a bearer token.

Permissions (`LOTO:LOCK`, `LOTO:RELEASE-ANY`, `LOTO:FORCE`, `LOTO:ADMIN`,
`LOTO:CONFIG`, `LOTO:AUDIT`) are granted to groups on the access control
screen. The details, and the known limits of the LDAP support, are in
[`DESIGN.md`](DESIGN.md) section 7.

## Database

SQLite by default, which is enough for a single instance. PostgreSQL is
supported for anything larger: set `LOTO_DB_DRIVER` and `LOTO_DB_DSN`. The
concurrency tests need PostgreSQL, because they depend on its row locking.

## Releases

Pushing a `v*` tag runs the checks, then publishes a multi-arch (amd64 and
arm64) image to GHCR and a GitHub release with static Linux binaries and
`SHA256SUMS`. The image is `FROM scratch`: a statically linked musl build,
with no `USER` set so you choose the uid.

## Development

```sh
CGO_ENABLED=1 go test -count=1 ./...
go vet ./...
gofmt -l .
```

To run the PostgreSQL tests as well, point `LOTO_TEST_POSTGRES_DSN` at a
scratch database (a `postgres://` URL). Run them after changing anything that
opens a transaction.

loto is built on [`webapp`](https://github.com/the-maldridge/webapp). To work
on both together, put a `go.work` next to the checkouts; it is git-ignored.
[`AGENTS.md`](AGENTS.md) has the commit conventions and onboarding for
contributors, human or otherwise.

## License

[ISC](LICENSE).
