# house

`housed` (`cmd/housed`) serves `HouseService`: buildings, floors, rooms,
device-to-room links, device renames, per-room aggregated readings (see
`aggregation.go`), occupancy and house mode. It can embed the `BridgeService`
facade (`service/bridge/facade`) on the same listener. `cmd/housecli` edits the
database directly.

## Persistence (`db/`)

- SQLite through the pure-Go `modernc.org/sqlite` driver (no CGO), with
  `golang-migrate/migrate/v4` migrations embedded by
  `//go:embed migrations/*.sql` and run in `db.NewDatabase`.
- Add a migration as a new numbered pair (`00000N_description.up.sql` and
  `.down.sql`) in `db/migrations`. Never edit an already-numbered migration that
  could have run against someone's existing database. Fetch `origin/main` first
  so two branches don't pick the same number.
