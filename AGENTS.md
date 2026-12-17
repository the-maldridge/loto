# AGENTS.md — loto

Onboarding for agents working in this repository.

## What this is

loto is a lock-out/tag-out service: humans and machines lock machines,
scopes carry limits on how much write work may be in flight, and
acquisition is transactional, aggregated in its refusals, and audited
end to end. `DESIGN.md` is the source of truth for the design; read it
before changing behavior, and record new decisions there as they land.

Built on `github.com/the-maldridge/webapp` (web + db layer: chi, gorm,
auth, modules, themes). During local development webapp is expected
adjacent at `../webapp`, wired in with a `go.work`.

## Commands

```bash
CGO_ENABLED=1 go test -count=1 ./...   # SQLite needs cgo
go vet ./...
gofmt -l .
```

The concurrency tests need PostgreSQL and are skipped unless
`LOTO_TEST_POSTGRES_DSN` holds a `postgres://` URL. Run them after
changing anything that opens a transaction.

## Commit conventions

- Heading: `<path>:<thing that changed>` — the path is what changed
  (e.g. `core: add transactional acquire`, `DESIGN.md: record scope
  limits`).
- Body: conventional-commit style prose.
- History on master is linear. Rebase, never merge commits.