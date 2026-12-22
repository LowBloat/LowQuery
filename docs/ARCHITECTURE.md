# Architecture

LowQuery is a Go desktop app built on Wails v3. The interface is Svelte 5 with the [CodeAtlas UI](https://ui.codeatlas.com.br/) components; everything that touches a database runs in the Go process.

```
┌──────────────── WebView (Svelte) ────────────────┐       ┌───────────────── Go (Wails v3) ─────────────────┐
│ SqlEditor (CodeMirror)   split.ts (per dialect)  │       │ main.go        window, `lowquery mcp`           │
│ QueryView → workspace.svelte.ts (tabs, sessions) │ Call  │ app/           Service.Invoke(cmd, args)        │
│ ResultGrid (virtualized)  explorer.svelte.ts     │ ────► │ profiles/      JSON + OS credential store       │
│ api.ts (typed wrappers) → host.ts (Wails calls)  │ ◄──── │ engines/       opens the driver of an engine    │
└──────────────────────────────────────────────────┘ events│ drivers/       Session interface                │
                                                           │   postgres/ oracle/ mysql/ sqlserver/ ...       │
                                                           └─────────────────────────────────────────────────┘
```

## Principles

1. **Each database is used the way it is meant to be used.** There is no generic ODBC/JDBC layer. Every engine gets its own driver package that speaks its native protocol, formats its own types and follows its own transaction and script conventions.
2. **Values cross into the interface as text.** Drivers format each value exactly (NUMERIC and NUMBER keep every digit, dates keep their precision) and send `string | null` plus a column kind (`number`, `text`, `temporal`, ...) the grid uses for alignment. JavaScript numbers never touch database values.
3. **Row limits are applied by the server.** A `SELECT` on a large table never streams everything just to show 500 rows.
4. **Secrets stay in the native process.** Passwords go from the connection dialog to the OS credential store and are read back only by Go.
5. **One session per tab.** Transactions never leak between tabs. The schema browser opens its own session per connection so it does not wait behind a long query.

## Go side (`main.go`, `internal/`)

| Path | Responsibility |
| --- | --- |
| `main.go` | Starts Wails with the embedded `dist/` and one bound service; `lowquery mcp` serves MCP before Wails starts. The frameless main window starts hidden and is shown once the page has painted (`window_painted`), with a five-second fallback; on macOS the hidden-inset title bar keeps the traffic lights |
| `app/` | The backend the interface calls: one bound method, `Service.Invoke(cmd, args)`, dispatches to a handler per command (the names `api.ts` uses); the session registry; password resolution (typed now, credential store, or none); events to the interface (`transfer-progress`, `update-progress`, `app-menu`) |
| `model/` | Types shared with the interface; their JSON shape is the contract with `src/lib/api.ts` |
| `apperr/` | The error every command returns: kind, native code, position, detail and hint |
| `profiles/` | `connections.json` in the user config folder; passwords in Windows Credential Manager, the macOS Keychain or the Secret Service, under the same names the earlier releases used |
| `engines/` | Opens a session with the driver of a profile's engine |
| `drivers/drivers.go` | The `Session` interface every engine implements, `StreamEvent`/`StreamBatch` (500 rows) and `WithFullValues` |
| `drivers/postgres/` | PostgreSQL session on `pgconn` (pgx); `value.go` decodes the binary format into server-style text |
| `drivers/oracle/` | Oracle session on `go-ora`, a pure Go driver, so no Oracle Client is installed; `goora.go` reaches a few unexported driver fields (column descriptions, the network session, the fetch size) by reflection; `tns.go` finds and parses `tnsnames.ora` |
| `drivers/mysql/` | MySQL and MariaDB session: `go-sql-driver/mysql` does the handshake, then `wire.go` speaks the command phase of the protocol |
| `drivers/sqlserver/` | SQL Server and Azure SQL session on `go-mssqldb` (TDS) |
| `drivers/sqlite/` | SQLite session on `ncruces/go-sqlite3` (SQLite compiled to Wasm and translated to Go, no cgo) |
| `drivers/redis/` | Redis and Valkey session on `go-redis` |
| `drivers/cassandra/` | Apache Cassandra session on `gocql` (`apache/cassandra-gocql-driver/v2`) |
| `drivers/mongodb/` | MongoDB session on the official Go driver (`go.mongodb.org/mongo-driver/v2`): `shell.go` reads mongosh commands, `literal.go` their values, `run.go` turns them into server commands, `format.go` writes BSON as text, `edit.go` saves grid edits |
| `drivers/clickhouse/` | ClickHouse session on the HTTP interface with `net/http`: `tsv.go` reads the rows the server formats, `errors.go` its error text, `sqltext.go` what a statement needs and the value literals, `catalog.go` the schema browser |
| `drivers/fixtures/` | Runs the SQL the interface writes (grid sort and filter, tree actions) against each real database |
| `mcp/` | `lowquery mcp`: MCP server over stdio for AI agents (`server.go` protocol and sessions, `tools.go`, `guard.go` statement checks, `catalog.go` search/foreign keys/plans per engine, `audit.go` activity log); see [AI.md](AI.md) |
| `transfer/` | Export to SQL, CSV and JSON and import from CSV and JSON (`export.go`, `import.go`, `sql.go` literals, `catalog.go` generated and identity columns, foreign key order) |
| `aisetup/` | The MCP command and the configuration of each AI client |
| `importers/` | Reads connection files of DBeaver, DataGrip, pgAdmin 4 and SQL Developer (`jdbc.go` parses JDBC URLs); passwords go from the file to the credential store without reaching the interface |
| `ojson/` | JSON objects that keep their key order (connection order, other programs' configuration files) |
| `textcodec/` | Reads text files as UTF-8, UTF-16 with a BOM, or Windows-1252 |
| `updater/` | Self-update from GitHub Releases (see [Updates](#updates)) |
| `legacystore/` | Reads the localStorage the Tauri builds kept (editor drafts, export preferences, sidebar width) from the WebView2 LevelDB or the WebKit SQLite files, from a temporary copy; the interface imports the missing entries once (`legacy_storage`, `src/lib/legacy-storage.ts`) |
| `menubar/` | Turns the menus the page describes (`set_app_menu`) into the native macOS menu bar; clicks come back as `app-menu` events. Windows and Linux keep the menus in the title bar |
| `tools/updatesign/` | Signs release files for the updater, writing the same `.sig` as `tauri signer sign` |

Driver tests against real servers live next to each driver (`integration_test.go`) and skip unless the engine's `LQ_<ENGINE>_*` variables are set (see CONTRIBUTING).

### PostgreSQL

- `pgconn` speaks the extended query protocol. Each statement is prepared first, which gives column types without executing it.
- Statements that return rows run through a portal executed with a row limit (`max_rows` = limit + 1), so the server stops at the limit. In autocommit mode the portal runs in the implicit transaction of its own Sync; in manual-commit mode it runs inside the user's transaction.
- Results arrive in binary format and are formatted the way the server prints them.
- An error inside a manual transaction rolls it back explicitly, since PostgreSQL rejects every later statement in that transaction anyway.
- Utility commands that cannot run in a transaction block (`VACUUM`, `CREATE DATABASE`, `... CONCURRENTLY`) always run outside one.
- NOTICE/WARNING messages are collected and returned with the result. Cancel uses the server's cancel protocol over a separate connection; if the server does not stop within 15 seconds, the connection is cut.

### Oracle

- `go-ora` is a pure Go implementation of the Oracle network protocol, so no Oracle Client is installed.
- The fetch size is set from the row limit (limit + 1, at most 1000 rows per round trip), and the cursor is closed at the limit without fetching the rest.
- SQL statements lose their trailing `;`, PL/SQL keeps it, and a `/` on its own line ends a block, as in SQL*Plus.
- `go-ora` never commits on its own: with autocommit on, the session commits after DML and PL/SQL.
- `DBMS_OUTPUT` is enabled when the session opens. After each non-query statement an anonymous block calls `DBMS_OUTPUT.GET_LINE` in a loop and returns the lines through out binds (up to 5000 lines).
- Cancel cancels the call's context: the server receives a break and stops the running statement or fetch with ORA-01013, and the session stays usable. If the driver loses track of the server's reply, the session reconnects; an open transaction is lost and the error says so.
- TNS aliases are resolved by `tns.go`, not by the driver: it searches the same places an Oracle client does plus clients on `PATH` and the Windows registry, reads Latin-1 files, follows `IFILE` and applies `NAMES.DEFAULT_DOMAIN`. The driver receives the full descriptor.

### MySQL and MariaDB

- `go-sql-driver/mysql` only opens the connection (dial, TLS, authentication). The session then takes over the network connection and speaks the command phase itself (`wire.go`), because the driver does not expose column origins, status flags or warning counts.
- Statements use the text protocol, so the server formats every value; binary-charset columns are shown as `0x...`.
- Row-returning statements run with `sql_select_limit` set to the limit + 1 and restored afterwards.
- Transaction state comes from the server status flags of the last OK packet.
- Warnings are read with `SHOW WARNINGS` when a statement reports any; cancel sends `KILL QUERY` from a short-lived second connection.

### SQL Server

- Each call is one batch (`GO` splits them in the interface), so `#temp` tables, `USE` and `SET` persist.
- `go-mssqldb` runs in message mode: result sets come one at a time, and `PRINT` and `RAISERROR` below severity 11 arrive as messages, shown as notices. A statement error does not stop the batch; the first error is reported once the whole response is read.
- Plain `SELECT`/`WITH` batches run with `SET ROWCOUNT` (limit + 1). Other batches keep the first result set up to the limit and read the rest of the response so the connection stays in sync.
- Manual commit mode uses `SET IMPLICIT_TRANSACTIONS ON`, and `@@TRANCOUNT`/`XACT_STATE()` after each call drive the transaction indicator.
- Windows authentication (SSPI, the signed-in account) is available when LowQuery runs on Windows; otherwise the driver signs in with user and password.
- Cancel sends a TDS attention through the call's context. If the server does not acknowledge it, the connection is reopened.

### SQLite

- `ncruces/go-sqlite3` runs SQLite without cgo. The connection is used by one call at a time; the row limit stops stepping at limit + 1.
- Cancel cancels the connection's interrupt context, which SQLite checks from its progress handler while a statement runs.
- Manual commit mode opens `BEGIN` before the first statement; the indicator follows `sqlite3_get_autocommit`.

### Redis

- Redis is not SQL: each editor line is one redis-cli command, split into arguments with redis-cli quoting rules and sent as is through `go-redis`.
- The connection speaks RESP3 (RESP2 on servers before Redis 6). Replies are parsed from raw RESP, so they keep their types, map order and binary strings, and are laid out as tables: scalars as one value, maps as field/value, arrays of pairs as columns, `INFO` as section/key/value rows.
- The tree lists databases (`db0`...) and up to 1000 keys per database with `SCAN` and `TYPE`; ▶ runs the read command that fits the key type.
- There is no autocommit: `MULTI` opens a queue that the toolbar's EXEC and DISCARD close. Cancel only works for blocking commands, through `CLIENT UNBLOCK` from a second connection.

### Apache Cassandra

- `gocql` speaks the CQL native protocol to Apache Cassandra 3.x, 4.x and 5.x. Statements are sent as text, unprepared (a `/**/` prefix stops gocql from preparing them), at consistency `LOCAL_ONE`; contact points are comma separated, and a local datacenter limits requests to its nodes. `USE` cannot run on a connection pool, so the session reconnects with the new keyspace.
- TLS: `prefer` tries TLS and falls back to plain TCP; `prefer` and `require` encrypt without validating the certificate; `verify-full` checks the chain against the system roots, but not the host name, because the driver connects to the addresses the cluster reports.
- Rows are read with paging: the page size is derived from the row limit and reading stops at `max_rows + 1`. Values keep their exact CQL text; collections, tuples, UDTs and vectors are valid CQL literals, so a cell can be pasted into an `INSERT`. `CQLLiteral` turns cell text back into a literal per column type (used by grid edits, export and import).
- There are no transactions: the session is always in autocommit mode (the interface hides the controls), `BEGIN BATCH ... APPLY BATCH` is one statement, and saving grid edits sends one logged batch. CQL writes are upserts, so an UPDATE or DELETE never reports a missing row.
- CQL has no server-side cancel. Cancel stops waiting; the coordinator finishes or times out on its own.
- Server warnings arrive as messages, like PostgreSQL notices.
- The schema browser reads `system_schema` (and `system_virtual_schema` for the virtual keyspaces of 4.0+): keyspaces are the schemas; tables, materialized views, types, functions and aggregates (named `name(argument types)`, since CQL allows overloads) and indexes are the objects. `DESCRIBE` is a cqlsh command, not part of the protocol, so `object_ddl` builds the `CREATE` statements from the catalog.
- Imports run one `INSERT` per row without a transaction (multi-partition batches are an anti-pattern in Cassandra), so a failed import leaves the rows already written.

### MongoDB

- MongoDB is not SQL: the editor takes mongosh commands (`show dbs`, `use shop`, `db.orders.find({...}).sort({...}).limit(n)`, `aggregate`, `insertOne`, `updateMany`, `findOneAndUpdate`, `createIndex`, `db.runCommand({...})`...). `shell.go` parses the call chain and `literal.go` the arguments: JavaScript object literals with the shell's constructors (`ObjectId`, `ISODate`, `NumberLong`, `NumberDecimal`, `UUID`, `BinData`, `Timestamp`, regular expressions) and Extended JSON wrappers (`{"$oid": ...}`). There is no JavaScript engine: variables, functions and loops are refused with a message.
- Every method becomes the server command it stands for (`find`, `aggregate`, `insert`, `update`, `delete`, `findAndModify`, `createIndexes`...) and runs through `RunCommand`, so options reach the server as written. Integers that fit 32 bits are ints and larger ones longs, so values keep their exact type (mongosh would round large ones to doubles).
- Row limits are applied by the server: `find` gets `limit` = the row limit + 1 (or the user's smaller limit), `aggregate` a final `$limit` stage unless it ends with `$out` or `$merge`.
- Documents become rows with a column per top-level field, in the order fields first appear (`_id` first); the column type lists the BSON types seen (`int|string`). Top-level numbers, strings and dates are shown bare (dates in ISO 8601 UTC); nested documents, arrays, longs (`NumberLong`), decimals (`NumberDecimal`) and `ObjectId`s are mongosh literals, so a cell can be pasted into a command. A command's reply is shown as field/value rows.
- One host connects directly to it, like mongosh; several hosts or a connection string use the driver's topology discovery. TLS `prefer` first tries a TLS handshake and falls back to plain TCP.
- There are no transactions in the editor (the controls are hidden). Grid edits run in a transaction on replica sets and sharded clusters; a standalone server has none, so they run one by one and the error says how many were saved.
- Cancel cancels the call's context: the driver closes the connection, and the server stops the operation when it sees the client gone.
- The tree lists databases as schemas and collections and views as objects (system collections left out); a collection's columns are the fields of its first 100 documents. `object_ddl` writes `db.createCollection(...)` with the collection's options and its `createIndex` commands, or `db.createView(...)`.
- Export writes a mongosh script (`.js`: collections, indexes, views, `insertMany` with every document), Extended JSON (relaxed like `mongoexport`, but longs keep `$numberLong` so they come back as longs) or CSV with a column per field. Import inserts JSON documents as they are and CSV rows as documents typed by their values, in batches of 500 without a transaction.

### ClickHouse

- The session speaks the HTTP interface with Go's own `net/http`, so there is no driver dependency and it works with self-hosted servers, ClickHouse Cloud and the usual proxies. TLS `prefer` tries HTTPS and falls back to HTTP when the server does not speak TLS.
- Rows come as `TabSeparatedWithNamesAndTypes`: the server writes every value, so integers up to 256 bits and decimals keep their digits, arrays, maps and tuples are literals that can be pasted back, and types newer than LowQuery still show. A statement with its own `FORMAT` clause shows the text it returns.
- The row limit is the server's `limit` setting (limit + 1). A user who may not change settings gets the same result: the response is closed after the last row needed.
- A query with a row limit is answered only once it ends (`wait_end_of_query`), so an error is an error and never half a result. Exports are streamed; an error the server writes after the first rows (the `__exception__` block, with a tag, or without one on 25.8, or the bare text of older servers) is recognized and never taken for a row.
- Requests are independent. The current database travels with each one, and `USE` is handled by the session after checking that the database exists. The first `SET` or temporary table opens a server session (`session_id`) that later requests share.
- Cancel closes the request and sends `KILL QUERY` for its `query_id`.
- There are no transactions (the controls are hidden) and results are never editable: the primary key only orders a table, so rows may repeat it and none can be addressed. Rows are changed with `ALTER TABLE ... UPDATE` or `DELETE FROM`; a message says when a mutation goes on in the background.
- The tree lists tables, views, materialized views and dictionaries; the `.inner` tables where materialized views keep their rows are left out.
- Exports write up to 10,000 rows per `INSERT` (each one becomes a part of the table). Replicated tables drop a block of rows equal to a recent one, taking it for a retry, so imports and the later blocks of a script carry an `insert_deduplication_token` of their own. A schema export leaves out the rows of tables that read them from somewhere else (Distributed, Merge, Kafka, URL...) with a warning, and creates materialized views that write to another table after the rows, so those rows are not written twice. Imports send blocks of 10,000 rows without a transaction, so a failed import leaves the blocks already written.

## Interface side (`src`)

| Path | Responsibility |
| --- | --- |
| `lib/engines/` | Engine registry (name, logo, default port, dialect) used by the picker and the sidebar |
| `theme.ts` | LowBloat theme for CodeAtlas: palette, zero radius, no shadows |
| `lib/host.ts` | The desktop host: backend calls (`Call.ByName` on `Service.Invoke`), events, native dialogs and the window, through the Wails runtime |
| `lib/api.ts` | Types and `invoke` wrappers for every command |
| `lib/sql/split.ts` | Script splitting per dialect: strings, quoted identifiers, nested comments, dollar quotes, `q'[...]'`, PL/SQL blocks |
| `lib/sql/ident.ts` | Identifier quoting and preview queries per engine |
| `lib/state/workspace.svelte.ts` | Tabs, sessions, execution, transactions, drafts, saving grid edits |
| `lib/state/edits.ts` | Pending grid edits per result and the changes sent to `apply_changes` |
| `lib/state/explorer.svelte.ts` | Schema browser and autocompletion namespace |
| `lib/state/actions.svelte.ts` | Context menu actions of the tree: confirmation dialogs, the table designer, statements run on the tree's session |
| `lib/state/transfer.svelte.ts` | Export, import and run-file dialogs: their own session, progress events, cancel |
| `lib/sql/ddl.ts` | CREATE/ALTER/RENAME/DROP/TRUNCATE and generated statements per engine, for the tree menus and the table designer |
| `lib/state/ai.svelte.ts` | AI agents dialog: client setup and activity |
| `lib/state/importer.svelte.ts` | Import dialog: detected tool files, preview, duplicate check |
| `lib/state/tns.svelte.ts` | Detected `tnsnames.ora` sources and aliases for the connection and import dialogs |
| `lib/state/updates.svelte.ts` | Update check, download progress and install |
| `lib/legacy-storage.ts` | One-time import of the Tauri builds' localStorage |
| `lib/components/` | Editor, grid, results, sidebar, dialogs |
| `lib/app-menu.ts`, `lib/components/TitleBar.svelte`, `lib/state/window-frame.svelte.ts` | Title bar and File/Query/View/Help menus (in the title bar on Windows and Linux, in the menu bar on macOS) |
| `lib/dev-mock.ts` | Development-only backend for `bun run dev` in a browser |

## Object DDL and tree actions

`object_ddl` returns the statements that create an object, read from each database's own catalog rather than rebuilt by guesswork:

| Database | Source |
| --- | --- |
| PostgreSQL | Tables built from `pg_attribute`, `pg_constraint` (`pg_get_constraintdef`), `pg_index` (`pg_get_indexdef`), triggers and comments; foreign keys follow as `ALTER TABLE`. Views, functions and sequences from `pg_get_viewdef`, `pg_get_functiondef` and `pg_sequence` |
| Oracle | `DBMS_METADATA.GET_DDL`, plus the table's own indexes, triggers and comments; functions, procedures, packages and types from `ALL_SOURCE` (spec and body) |
| MySQL, MariaDB | `SHOW CREATE TABLE/VIEW/FUNCTION/PROCEDURE/SEQUENCE`, triggers with `SHOW CREATE TRIGGER`, routines between `DELIMITER` lines |
| SQL Server | `OBJECT_DEFINITION` for views, routines and triggers; tables, sequences, synonyms and alias types scripted from `sys.*` views; batches separated by `GO` |
| SQLite | The statements kept in `sqlite_schema` for the table, its indexes and triggers |
| Apache Cassandra | `system_schema`: `CREATE TABLE` with its primary key, clustering order and options followed by the table's `CREATE INDEX` statements; materialized views, types, functions, aggregates, indexes and keyspaces |
| MongoDB | `listCollections` and `listIndexes`: `db.createCollection` with the collection's options (validator, capped, time series...) and its `createIndex` commands; `db.createView` with the view's pipeline |
| ClickHouse | `SHOW CREATE TABLE`, `DICTIONARY` and `DATABASE` |

The statements the menus and the table designer run come from `lib/sql/ddl.ts`. They run one at a time on the tree's session (never a tab's, so an open transaction in a tab is not touched), and every one is shown before it runs. `lib/sql/ddl.fixtures.json` holds them for a fixed scenario per dialect; `internal/drivers/fixtures` runs that scenario on every database in CI, including a round trip of the DDL each driver reads back (drop the object, run its DDL, compare the columns).

## Export and import

`internal/transfer` moves data in and out on a session opened for the job, so the tree and the tabs stay usable:

- **Reading rows.** `Session.Stream` sends the columns and then batches of `StreamBatch` (500) rows, straight from each driver's cursor (a PostgreSQL portal in a read-only snapshot, the MySQL text protocol, the TDS stream, the Oracle cursor, SQLite steps, Cassandra pages). The export runs it under `drivers.WithFullValues`, so values are formatted as in the grid but in full (binary values are not cut to the preview size). Cancelling the job's context stops the reader; cancel also stops the query on the server through `Session.Cancel`.
- **SQL scripts** (`export.go`, `sql.go`): the structure comes from `object_ddl`, tables in foreign key order (`catalog.go`), foreign keys PostgreSQL and SQL Server script as `ALTER TABLE` moved to the end, MySQL wrapped in `FOREIGN_KEY_CHECKS = 0`. Rows become INSERTs with literals each database reads back exactly (`decode(..., 'hex')`, `0x...`, `HEXTORAW`, `X'...'`, `TIMESTAMP '...'`, CLOB pieces in Oracle, backslashes in MySQL), generated columns left out, and identity columns kept: `OVERRIDING SYSTEM VALUE` and `setval` in PostgreSQL, `SET IDENTITY_INSERT` in SQL Server, `START WITH LIMIT VALUE` in Oracle.
- **CSV and JSON**: one file per table; *CSV for Excel* uses `;`, a BOM and CRLF.
- **Import** (`import.go`): the file is decoded (UTF-8, UTF-16, Windows-1252), the delimiter and header detected, columns matched by name, and values converted for the column type (`1.234,56`, `31/12/2024`, `sim`/`não`). Rows go in batches of INSERTs (the same literal writer) in one transaction.
- `roundtrip_test.go` exports a table with awkward values on every database in CI and loads it back from the SQL script, CSV, CSV for Excel and JSON.

Scripts are split in the interface so the editor knows where each statement starts. Each statement is a separate command call: results appear as they finish, and an error position maps back to the document.

## Editing results

A result is editable only when the driver can prove which table row each grid row is. Every driver answers that in `Execute` by setting `ExecResult.editable` (table, the table column behind each result column or `null` for expressions, and the result columns that hold the key) or `readOnlyReason`. The key is the primary key, otherwise a unique key whose columns are all NOT NULL. Detection never fails a query and costs at most one extra round trip, usually cached per table on the session.

| Database | Where the source table comes from | Why a result is read-only |
| --- | --- | --- |
| PostgreSQL | Table OID and attribute number of each column in the row description; key and types from `pg_index`/`format_type` | Several tables, any join (a self-join reports one OID), UNION, views |
| Oracle | The SQL is read by a small parser that accepts `SELECT columns FROM [schema.]table [alias] [WHERE/ORDER BY/FETCH/OFFSET/FOR]` only; the names are checked against the result columns and resolved in the dictionary like Oracle does (schema, then public synonym) | Joins, subqueries in FROM, WITH, DISTINCT, GROUP BY, set operators, hierarchical queries, views, database links |
| MySQL, MariaDB | `org_table`/`org_name`/`schema` of each column plus the alias, read by `wire.go`; key from `information_schema` | Several tables or aliases, set operators, views, temporary tables |
| SQL Server | `sys.dm_exec_describe_first_result_set` in browse mode, with the keys from `sys.indexes` in the same batch | Several tables or the same table twice, a table in another database, set operators; computed and rowversion columns are not editable |
| SQLite | Column metadata (`sqlite3_column_table_name`) checked against `EXPLAIN QUERY PLAN`; `rowid` works as the key of a table without one | Compound selects, more than one table scan, results without the key |
| Apache Cassandra | The table of each result column (the result metadata names it); keys from `system_schema.columns` | Several tables, aliases, counters, materialized views, system tables, results without the whole primary key |
| MongoDB | A `find` or `findOne` on one collection; documents are matched by `_id` and fields set with `$set`, converted back to the column's BSON type | `aggregate`, views, system collections, projections that compute or reshape fields, results without `_id` |
| ClickHouse | — | Always: tables have no unique key |

`apply_changes` receives the target and a list of updates (old key plus new values), deletes and inserts. Each driver builds one statement per change with quoted, schema-qualified names and binds every value, converting the text the grid shows back into the column type the engine's own way (typed binds or explicit conversions that do not depend on session date or number formats). Every UPDATE and DELETE must touch exactly one row. With autocommit on the whole save is one transaction; inside an open transaction it runs behind a savepoint, so a failed save is undone without losing earlier work. After saving, the interface runs the query again to show what the database now holds.

## Updates

`internal/updater` reads the same `latest.json` manifest and trusts the same minisign public key as the Tauri builds, so Tauri installs and Go installs update from one release.

- `updater.Detect` works out whether this copy can install updates: the Windows setup, a macOS `.app` in a writable folder, a writable AppImage, or a `.deb`/`.rpm` install. The Arch package and portable copies are only told that a new version exists.
- The package for this platform is downloaded and its signature checked: a Tauri signature (base64 of a minisign signature) whose trusted comment, when it names a version, must match the announced one. The signature is checked again just before install.
- Install: on Windows the NSIS setup runs with `/P /UPDATE /R` and the app quits; on macOS the new bundle replaces the old one; on Linux the AppImage is replaced, or the `.deb`/`.rpm` goes to `dpkg`/`rpm` through `pkexec`. The app then restarts.
- `tools/updatesign` signs the release files with the key in `TAURI_SIGNING_PRIVATE_KEY` and refuses a key that does not match `updater.PublicKey` unless `-any-key` is given. The release workflow runs it on every updater file.

## Packaging (`packaging/`)

| Path | Responsibility |
| --- | --- |
| `common.sh` | Shared by the build scripts: version, output folders (`build/release/`), the `wails3` tool matching `go.mod` |
| `windows/` | NSIS setup (`installer.nsi`) and portable zip; the setup installs over a Tauri install in place and keeps its layout and registry values |
| `macos/` | Universal, ad-hoc signed `LowQuery.app`, as `.app.tar.gz` for the updater and as a `.dmg` |
| `linux/` | `.deb` and `.rpm` (nfpm, same package name and files as the Tauri packages), AppImage and portable `.tar.gz` |
| `arch/` | pacman package built with `makepkg` in an Arch container, and the PKGBUILD template for releases |
| `test/` | `mcp-smoke.sh` checks that `lowquery mcp` answers over stdio; `windows-upgrade.ps1` installs the Tauri setup, upgrades it with the new one and uninstalls, in CI |
| `icons/` | App icons |

## Adding a database engine

1. Open a [database support issue](https://github.com/LowBloat/LowQuery/issues/new?template=database_support.yml) describing the driver and the engine conventions to follow.
2. Add a package under `internal/drivers/` that implements `drivers.Session`: connect, execute (with a server-side row limit), transactions, cancel when the protocol allows it, the metadata queries, `Stream`, and result editing (or a read-only reason for every result). Add a case to `engines.Open` in `internal/engines`.
3. Add the engine to `Engine` in `internal/model` and in the interface (`src/lib/engines/`, re-exported by `src/lib/api.ts`), its connection fields to the dialog, its dialect to `split.ts` and the editor, and its quoting rules to `ident.ts`.
4. Add integration tests that skip unless the engine's `LQ_<ENGINE>_*` variables are set, and a CI job that runs them with the engine in a container.
