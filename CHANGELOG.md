# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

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
