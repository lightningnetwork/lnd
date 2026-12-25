# SQLite support in LND

With the introduction of the `kvdb` interface, LND can support multiple database
backends. One of the supported backends is 
[sqlite](https://www.sqlite.org/index.html). This document describes how use 
LND with a sqlite backend.

Note that for the time being, the sqlite backend option can only be set for 
_new_ nodes. Setting the option for an existing node will not migrate the data. 

## Supported platforms and architectures

Note that the sqlite backend is _not_ supported for Windows (386/ARM) or for 
Linux (PPC/MIPS) due to these platforms [not being supported by the sqlite 
driver library.](
https://pkg.go.dev/modernc.org/sqlite#hdr-Supported_platforms_and_architectures)

## Configuring LND for SQLite

LND is configured for SQLite through the following configuration options:

* `db.backend=sqlite` to select the SQLite backend.
* `db.sqlite.timeout=...` to set the connection timeout. If not set, no
  timeout applies.
* `db.sqlite.busytimeout=...` to set the maximum amount of time that a db call 
  should wait if the db is currently locked.
* `db.sqlite.pragmaoptions=...` to set a list of pragma options to be applied 
  to the db connection. See the 
  [sqlite documentation](https://www.sqlite.org/pragma.html) for more 
  information on the available pragma options.

## Default pragma options

Currently, the following pragma options are always set:

```
foreign_keys=on
journal_mode=wal
busy_timeout=5000 // Overried with the db.sqlite.busytimeout option.
```

The following pragma options are set by default but can be overridden using the
`db.sqlite.pragmaoptions` option:

``` 
synchronous=full
auto_vacuum=incremental
fullfsync=true // Only meaningful on a Mac. 
```

## Auto-compaction

SQLite keeps the disk space of deleted data in the database file and reuses it
for new data. This means that the file does not shrink on its own after deleting
data, for example with `lncli deletepayments` or `lncli deletefwdhistory`.

To return this space to the file system, set the following option and restart
`lnd`:
```
db.sqlite-auto-compact=true
```

The database files are then compacted once on every startup, before `lnd` opens
them. Startup is blocked until the compaction is complete, which can take a long
time if a lot of data was deleted. Interrupting it is safe, the next startup
continues where it left off. Note that:

* Only the space of data that was actually deleted can be returned. The state of
  channels that were closed with the sqlite backend, including their revocation
  logs, is currently kept in `channel.sqlite`.
* A database that was not created with `auto_vacuum=incremental` is skipped with
  a warning.
* The `wallet.sqlite` and `neutrino.sqlite` files are not compacted.

Alternatively, the `incremental_vacuum` pragma option can be used. It is run for
every new database connection, not only on startup, and needs the write lock of
the database each time:
```
// Use N to restrict the maximum number of pages to be removed from the 
// freelist.
db.sqlite.pragmaoptions=incremental_vacuum(N) 

// Omit N if the entire freelist should be cleared.
db.sqlite.pragmaoptions=incremental_vacuum
```

Example as follows:
```
[db]
db.backend=sqlite
db.sqlite.timeout=0
db.sqlite.busytimeout=10s
db.sqlite.pragmaoptions=temp_store=memory
db.sqlite-auto-compact=true
```
