# Contributing to flexitype

Thanks for your interest in flexitype. This guide covers how to build,
test and propose changes.

## Development

```bash
go build ./...                        # everything compiles without a database
go test ./...                         # Go suites (goconvey Given/When/Then)
go vet ./... && golangci-lint run ./... # static analysis
ast-grep scan                         # project rules (.ast-grep/rules)
ast-grep test --skip-snapshot-tests   # the rules' own examples
cd web && npm ci && npm test          # console tests + component guard
```

Each nested module (`client`, `cmd/flexitype`, `conformance`,
`infrastructure/gcppubsub` and the modules in `examples/`) is a separate Go
module. Run `go vet` and `golangci-lint run ./...` inside each one, as CI does.

Some tests exercise PostgreSQL; CI runs them against a Postgres 16 service.
Locally, point the DB env vars (see [docs/configuration.md](docs/configuration.md))
at any Postgres 16 instance.

Each DB-backed test package gets **its own schema** inside that database, via
`internal/testdb`. Go runs different packages' tests in parallel, and the
suites truncate and seed the same table names, so sharing one schema made them
collide non-deterministically — a duplicate-key error deep inside a fixture
helper, in a test unrelated to the change under review, which a re-run cleared.

If you add a DB-backed test package, call `testdb.Open(t, "<unique-name>")` and
`testdb.TruncateAll(t, pool)` rather than connecting to the DSN directly, and
pick a name no other package uses.

### Migrations

Read [docs/upgrades.md](docs/upgrades.md) before adding one. An index on
`flexitype_attribute_value` must be built `CONCURRENTLY` in a file declaring
`-- +flexitype:no-transaction`, and moving data belongs in a batched backfill
step rather than in the migration. `TestEmbeddedMigrationDirectives` enforces
part of this in CI.

### Coverage

```bash
FLEXITYPE_TEST_DSN=postgres://... ./scripts/coverage.sh   # report
MIN_COVERAGE=90 ./scripts/coverage.sh                     # enforce a floor
COVERAGE_HTML=cov.html ./scripts/coverage.sh              # browsable report
```

CI runs the same script with a floor. The floor **ratchets upward** as coverage
lands — raise it when you add tests, never lower it to make a build pass. Run
with a DSN: the Postgres suites skip without one and the total drops sharply.

Process wiring and sample code (`cmd/`, `examples/`, `internal/demo`) are
excluded from the measured set; that list is deliberately short, and adding to
it needs a real justification rather than being a way to dodge a test.

### Lint

CI runs golangci-lint (pinned version, config in `.golangci.yml`) and
ast-grep (rules in `.ast-grep/rules`) on Go 1.27. Fix the code, not the
config. An exception that stays has its reason written next to it:

- In `.golangci.yml`, each exclusion has a comment.
- In the code, each `//nolint:<linter>` names the rule and the reason.
- In the code, each `// ast-grep-ignore: <rule>` has a reason comment on the
  line above it.

golangci-lint builds with the `stress` tag, so it checks the stress harness
too.

The ast-grep rules for library code (no `os.Getenv`, no `log`, no
`context.Background`, no `panic`, no `time.Now`) do not apply to these
paths:

| Path | Reason |
|---|---|
| `cmd/`, `examples/` | They are programs, not library code. |
| `internal/config`, `internal/telemetry` | Only `cmd/flexitype` imports them. They read the binary's environment. |
| `internal/testdb` | Test support. It reads the test database DSN. |

Library code reads the time from the injected clock (`uow.WithNow`,
`flexitype.WithClock`). A measurement of elapsed time is the exception: it
needs the real monotonic clock, so it keeps `time.Now` with an ignore.

A test waits on a channel or a condition, not on `time.Sleep`. To wait until
a goroutine blocks on a Postgres lock, call `testdb.AwaitBlocked`. A sleep
that stays is the workload itself (for example, simulated handler latency),
and it has an ignore with that reason.

## Conventions

- **Tests** are goconvey `Given / When / Then`. The outermost `Convey` block
  starts with "Given". Each other description starts with "Given", "When" or
  "Then". There are two exceptions:
  - The `client` module is a stdlib-only SDK. Its tests use
    `t.Run("Given ...")` subtests in place of goconvey.
  - The stress harnesses (`stress*_test.go`, build tag `stress`) measure load
    and log timings. They assert no behavior, so they use a plain
    `testing.T`.
- **Errors** carry stable machine codes (`domain/errors`); don't invent new
  HTTP status mappings ad hoc.
- **Writes** flow through the unit of work; repositories join the caller's
  transaction via `WithTx`.
- **SQL** uses `?` placeholders with `sqlx` dollar rebinding, never string
  interpolation of user input.
- **Console** components must be imported in the SFC that uses them —
  `npm run check:components` enforces this.
- Match the surrounding code's naming, comment density and idiom.

## Pull requests

1. Branch from `main`. Direct pushes to `main` are blocked.
2. Keep a PR focused on one change; write a description covering the
   problem, the fix and how you verified it.
3. All CI checks (build/test, lint, vuln scan, web) must pass. Branch
   protection requires the branch to be up to date with `main`.
4. Update `CHANGELOG.md` under `## [Unreleased]` for user-facing changes.
5. For API changes, update `api/openapi.yaml` (it is validated in CI) and,
   if the surface is versioned, note the compatibility impact per
   [docs/api-stability.md](docs/api-stability.md).

## Reporting

Security vulnerabilities: see [SECURITY.md](SECURITY.md). Bugs and feature
requests: open a GitHub issue.
