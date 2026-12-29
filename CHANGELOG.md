# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.1] - 2026-12-29

Released as `v0.3.1`.

### Dependencies

- [`book`](https://github.com/luminyra/book/compare/v0.3.0...v0.3.1) updates its Go module dependencies, including `cask v0.8.1`.

## [0.3.0] - 2026-12-23

Released as `v0.3.0`.

### Changed

- A SQL ledger reads rows with cask's `Get` and `List`, so cask's hooks, such as the tracing of obs/otelcask, see the statements, and `Account`, `Transfer` and `Entries` outside a transaction follow `cask.DB.OnReplica`.
- Requires cask v0.8.0, for `cask.Time`.

## [0.2.1] - 2026-12-20

Released as `v0.2.1`.

### Fixed

- `Post` and `Capture` reject with `ErrInvalid` a code that is not UTF-8 or holds control characters, and metadata keys or values that hold NUL. PostgreSQL refused them with a driver error while the memory ledger accepted them.
- A hold's `ExpiresAt` is kept to the microsecond, so the value `Post` returns equals the one `Transfer` reads back.
- `Account.Available` returns `math.MinInt64` instead of a wrapped value when an overdrawn account without `NoOverdraft` has more held than the int64 range allows.

### Changed

- The documentation of `Expire` and of lock ordering describes the savepoints used inside a caller's transaction and the rare deadlock of a capture or release racing the commit of its hold.

## [0.2.0] - 2026-12-18

Released as `v0.2.0`.

### Changed

- The SQL store uses cask v0.6.0's dialect helpers (`Dialect.Rebind`, `Dialect.TimeArg`, `ScanTime`, `Dialect.Is`, and `Dialect.Classify` for duplicate transfer IDs) instead of its own copies. Timestamps are passed to PostgreSQL in UTC; stored values are unchanged.

## [0.1.1] - 2026-12-18

Released as `v0.1.1`.

### Fixed

- `Post`, `Capture`, `Release` and `Expire` run under a savepoint in the caller's transaction, so a refused batch records none of its transfers even when the caller commits anyway.
- `Capture`, `Release` and `Expire` lock a hold's accounts before the hold, as `Post` does, so they no longer deadlock with a concurrent `Post` of the same hold on PostgreSQL.
- Duplicate transfer IDs are detected only from the driver's error code; the `cask.ErrConflict` check could never match, as the ledger's statements do not pass through cask.

## [0.1.0] - 2026-12-15

Released as `v0.1.0`.

### Added

- `Ledger` with `Open`, `Account`, `Post`, `Transfer`, `Capture`, `Release`, `Expire` and `Entries`: a double-entry ledger of single-currency accounts and transfers in int64 minor units.
- Idempotent transfers and captures by caller-chosen ID; `ErrConflict` for other contents under a recorded ID.
- Atomic batches, `NoOverdraft` accounts with `ErrInsufficientFunds`, holds with timeouts, and statements with running balances.
- `New` on a cask DB for PostgreSQL and SQLite, joining the transaction its context carries, with `Schema` and `CreateTables`; `NewMemory` for tests.
- `booktest.Run`, the suite every ledger passes.

[Unreleased]: https://github.com/luminyra/book/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/luminyra/book/releases/tag/v0.1.0
