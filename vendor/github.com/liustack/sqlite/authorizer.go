// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// Authorizer is the program's rules for the statements it runs, given with
// WithAuthorizer: SQLite's own authorizer callback
// (https://sqlite.org/c3ref/set_authorizer.html).
//
// SQLite calls it as it prepares a statement, once for each thing the
// statement does: each table and column it reads, each table it writes, each
// function it calls, and so on. action says what, and arg3, arg4, schema and
// trigger are SQLite's four strings, "" where SQLite gives none: the third
// and fourth arguments of the callback, whose meaning depends on the action
// (see each Action constant), the database ("main", "temp" or the name of an
// attached one), and the trigger or view the access comes from.
//
// It returns AuthAllow, AuthDeny (the prepare fails with an error of code
// AUTH, or ERROR for ActionFunction, as SQLite gives it) or AuthIgnore (for
// ActionRead the column reads as NULL, for the other actions SQLite skips
// them or denies them, as its docs say). An error, or a panic, denies, and
// the call fails with an error of code AUTH that unwraps to that error: the
// connection stays good.
//
// It is asked about every statement of the program, and about every one
// SQLite prepares beneath it: the triggers it fires, the views it reads,
// what FTS5 and R*Tree prepare. That includes the BEGIN, COMMIT and
// ROLLBACK of BeginTx, Commit and Rollback (ActionTransaction, with arg3
// "BEGIN", "COMMIT" or "ROLLBACK": SQLite does not say which BEGIN). The
// one statement it is not asked about is the ROLLBACK with which the driver
// ends a transaction the program left open or whose ROLLBACK it refused:
// no rule can keep a transaction, or the file's write lock, past a call of
// the program. NeededByDriver says what a rule should allow.
//
// SQLite may ask about a statement more than once: it prepares a
// statement again after a change of the schema, and the driver prepares
// some statements twice. A statement the driver kept (docs/how-it-works/query-cache.md)
// is not asked about again when it runs again. So it must give the same
// answer for the same arguments for the life of the connector. It may run
// on any connection of the connector, from several goroutines at once, and
// must not use the database.
type Authorizer func(action AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error)

// AuthResult is the answer of an Authorizer.
type AuthResult int

// The answers of an Authorizer: SQLITE_OK, SQLITE_DENY and SQLITE_IGNORE.
const (
	AuthAllow  AuthResult = 0
	AuthDeny   AuthResult = 1
	AuthIgnore AuthResult = 2
)

// AuthAction is what SQLite asks an Authorizer about: its action codes
// (https://sqlite.org/c3ref/c_alter_table.html). The comment of each says
// what arg3 and arg4 hold.
type AuthAction int

const (
	ActionCreateIndex       AuthAction = 1  // CREATE INDEX: index name, table name
	ActionCreateTable       AuthAction = 2  // CREATE TABLE: table name, ""
	ActionCreateTempIndex   AuthAction = 3  // CREATE TEMP INDEX: index name, table name
	ActionCreateTempTable   AuthAction = 4  // CREATE TEMP TABLE: table name, ""
	ActionCreateTempTrigger AuthAction = 5  // CREATE TEMP TRIGGER: trigger name, table name
	ActionCreateTempView    AuthAction = 6  // CREATE TEMP VIEW: view name, ""
	ActionCreateTrigger     AuthAction = 7  // CREATE TRIGGER: trigger name, table name
	ActionCreateView        AuthAction = 8  // CREATE VIEW: view name, ""
	ActionDelete            AuthAction = 9  // DELETE: table name, ""
	ActionDropIndex         AuthAction = 10 // DROP INDEX: index name, table name
	ActionDropTable         AuthAction = 11 // DROP TABLE: table name, ""
	ActionDropTempIndex     AuthAction = 12 // DROP INDEX of a temp index: index name, table name
	ActionDropTempTable     AuthAction = 13 // DROP TABLE of a temp table: table name, ""
	ActionDropTempTrigger   AuthAction = 14 // DROP TRIGGER of a temp trigger: trigger name, table name
	ActionDropTempView      AuthAction = 15 // DROP VIEW of a temp view: view name, ""
	ActionDropTrigger       AuthAction = 16 // DROP TRIGGER: trigger name, table name
	ActionDropView          AuthAction = 17 // DROP VIEW: view name, ""
	ActionInsert            AuthAction = 18 // INSERT into a table: table name, ""
	ActionPragma            AuthAction = 19 // PRAGMA: its name, its argument or ""
	ActionRead              AuthAction = 20 // a column read: table name, column name ("" for a table none of whose columns is read)
	ActionSelect            AuthAction = 21 // a SELECT, also one inside another statement: "", ""
	ActionTransaction       AuthAction = 22 // BEGIN, COMMIT, END or ROLLBACK: the operation, ""
	ActionUpdate            AuthAction = 23 // a column UPDATE sets: table name, column name
	ActionAttach            AuthAction = 24 // ATTACH: the file name when it is a string literal, else ""
	ActionDetach            AuthAction = 25 // DETACH: the database name, ""
	ActionAlterTable        AuthAction = 26 // ALTER TABLE: the database name, table name
	ActionReindex           AuthAction = 27 // REINDEX: index name, ""
	ActionAnalyze           AuthAction = 28 // ANALYZE: table name, ""
	ActionCreateVtable      AuthAction = 29 // CREATE VIRTUAL TABLE: table name, module name
	ActionDropVtable        AuthAction = 30 // DROP TABLE of a virtual table: table name, module name
	ActionFunction          AuthAction = 31 // a function call: "", function name
	ActionSavepoint         AuthAction = 32 // SAVEPOINT, RELEASE or ROLLBACK TO: the operation, savepoint name
	ActionRecursive         AuthAction = 33 // a recursive common table expression: "", ""
)

// NeededByDriver says the rules should allow action with arg3 and arg4 for
// the driver and SQLite to work: ActionTransaction, which BeginTx, Commit
// and Rollback run, and the read of PRAGMA data_version (ActionPragma with
// arg3 "data_version" and arg4 ""), which FTS5 runs as it evaluates MATCH.
// data_version only reads, with an argument too.
//
// Allowing ActionTransaction allows the program's own SQL to begin and end
// transactions as well. A BEGIN it runs takes no write lock until its
// transaction writes, and a write transaction it opened holds the write
// lock of the file until it ends or its connection goes back to the pool,
// where the driver rolls it back.
func NeededByDriver(action AuthAction, arg3, arg4 string) bool {
	switch action {
	case ActionTransaction:
		return true
	case ActionPragma:
		return strings.EqualFold(arg3, "data_version") && arg4 == ""
	}
	return false
}

// WithAuthorizer makes fn the authorizer of every connection of the
// connector (see Authorizer). A connector has one: a second one fails the
// connector. Register does not take it.
//
// The connections of a connector with an authorizer never merge their
// writes with those of other connections (docs/how-it-works/group-commit.md): each
// write still waits its turn for the write lock of the file, and commits on
// its own. Replication (package replica) goes on for the file, and the
// queue (package queue) works on it, through a *sql.DB of the program
// opened without an authorizer: replica.Start and queue.New refuse one
// with an authorizer.
//
// The driver promises nothing about security with it. It is SQLite's
// interface, and the rules are the program's own. SQLite's advice for SQL
// that is not trusted is at https://sqlite.org/security.html, and the
// README says where SQLite does not ask an authorizer.
func WithAuthorizer(fn Authorizer) Option {
	return Option{func(o *options) error {
		switch {
		case fn == nil:
			return errors.New("sqlite: the authorizer is nil")
		case o.auth != nil:
			return errors.New("sqlite: a connector has one authorizer, and was given two")
		}
		o.auth = func(op int, a, b, db, trigger string) (int, error) {
			r, err := fn(AuthAction(op), a, b, db, trigger)
			return int(r), err
		}
		return nil
	}}
}

// Limit is a run-time limit of SQLite, for WithLimit
// (https://sqlite.org/c3ref/c_limit_attached.html).
type Limit int

// The limits of sqlite3_limit, each SQLITE_LIMIT_ and the name in sqlite3.h.
const (
	LimitLength            Limit = 0  // the length of a string or BLOB, or of a row, in bytes
	LimitSQLLength         Limit = 1  // the length of the SQL of a statement, in bytes
	LimitColumn            Limit = 2  // the columns of a table, an index, a result, ORDER BY or GROUP BY
	LimitExprDepth         Limit = 3  // the depth of an expression, and of nested subqueries and views
	LimitCompoundSelect    Limit = 4  // the terms of a compound SELECT (UNION and the like)
	LimitVDBEOp            Limit = 5  // the size of the program of a statement
	LimitFunctionArg       Limit = 6  // the arguments of a function
	LimitAttached          Limit = 7  // the databases attached with ATTACH
	LimitLikePatternLength Limit = 8  // the length of the pattern of LIKE or GLOB
	LimitVariableNumber    Limit = 9  // the largest number of a parameter
	LimitTriggerDepth      Limit = 10 // the depth of triggers that fire triggers
	LimitWorkerThreads     Limit = 11 // the threads a statement may start (the driver's SQLite starts none)
	LimitParserDepth       Limit = 12 // the depth of the parser's stack
	LimitSchema            Limit = 13 // the tables, indexes, triggers and views of a schema
	LimitTriggerSteps      Limit = 14 // the statements of a trigger
)

// The lowest values WithLimit takes for the limits the driver's own
// statements meet (driverStatements), and the reads of the schema SQLite
// runs for them, measured by TestLimitFloors. To read a schema SQLite
// parses the CREATE TABLE of its schema table, 71 bytes and 5 columns,
// selects from the table with an expression, and counts the table as an
// object of the schema. And SQLite's own floor of LimitLength, to which
// sqlite3_limit raises a lower value. Every other limit stops none of them,
// even at 0.
const (
	minSQLLength = 71
	minColumn    = 5
	minExprDepth = 1
	minVDBEOp    = 42
	minSchema    = 1
	minLength    = 30
)

// driverStatements are the statements the driver runs itself on a
// connection after its rules are set: those of transactions and of group
// commit, failure paths included, and the read of the journal mode with
// which replica.Start binds a database (replhook.Bind).
var driverStatements = []string{
	"BEGIN", "BEGIN IMMEDIATE", "BEGIN EXCLUSIVE", "COMMIT", "ROLLBACK",
	"SAVEPOINT merge", "ROLLBACK TO merge", "RELEASE merge", "SAVEPOINT flush", "RELEASE flush",
	"PRAGMA main.journal_mode",
}

// WithLimit sets limit to n on every connection of the connector, with
// sqlite3_limit (https://sqlite.org/limits.html), as the connection opens
// (after WithInit). SQLite lowers n to the most it was built with. A later
// WithLimit of the same limit wins. Register does not take it.
//
// It holds for every statement of the connection, the driver's own too, and
// those package queue runs on it. So it refuses values that would stop the
// driver's own statements, or the reads of the schema SQLite runs for them:
// below 71 for LimitSQLLength, 5 for LimitColumn, 1 for LimitExprDepth,
// 42 for LimitVDBEOp and 1 for LimitSchema (the other limits stop none of
// them, even at 0). It also refuses a LimitLength below 30, which SQLite
// would raise to 30.
//
// SQLite reads the schema of an attached database with SQL of 42 bytes and
// the name of the database. Past LimitSQLLength the read fails, and past
// LimitLength SQLite reads no schema at all, with no error: the tables of
// the database are missing, and a CREATE TABLE makes a second table of a
// name the file has. So with either limit, a database attached under a name
// whose SQL would not fit is refused: in WithInit or the DSN, the open of
// the connection fails, and in the program's SQL, the ATTACH fails and the
// database is detached again. A name of up to 27 bytes always fits a
// LimitLength, and one of up to 29 bytes the lowest LimitSQLLength.
//
// For a database in a file, LimitLength must also reach the length of the
// full path of the database and 21. To commit a transaction that holds two
// databases or more not in WAL mode, the main one included, SQLite names a
// file after that path, 20 bytes longer, and past LimitLength the COMMIT
// fails with out of memory. BEGIN IMMEDIATE holds every attached database.
// Whether a transaction will hold two such databases depends on the SQL, so
// a lower LimitLength fails the open of every connection of a database in a
// file, whatever it attaches.
//
// Limits on what a schema holds (LimitSchema, LimitTriggerSteps, and the
// limits a CREATE statement meets) are checked when SQLite reads the
// schema: a database past them fails every statement of the connector.
//
// The connections of a connector with limits merge their writes with each
// other as before (docs/how-it-works/group-commit.md), but for LimitVDBEOp: past it
// SQLite fails a statement as out of memory, which would fail the other
// writes of its batch, so its connections never merge.
func WithLimit(limit Limit, n int) Option {
	return Option{func(o *options) error {
		floor := map[Limit]int{
			LimitLength: minLength, LimitSQLLength: minSQLLength, LimitColumn: minColumn,
			LimitExprDepth: minExprDepth, LimitVDBEOp: minVDBEOp, LimitSchema: minSchema,
		}[limit]
		switch {
		case limit < LimitLength || limit > LimitTriggerSteps:
			return fmt.Errorf("sqlite: unknown limit %d", int(limit))
		case n < floor || n > math.MaxInt32:
			return fmt.Errorf("sqlite: limit %d: %d, want %d to %d", int(limit), n, floor, math.MaxInt32)
		}
		o.limits = append(o.limits, [2]int{int(limit), n})
		return nil
	}}
}

// WithDefensive turns on SQLITE_DBCONFIG_DEFENSIVE on every connection of
// the connector, as it opens (after WithInit): SQL cannot corrupt the
// database on purpose, as with PRAGMA writable_schema=ON, which then does
// nothing (https://sqlite.org/c3ref/c_dbconfig_defensive.html). Its
// connections merge their writes as before. Register does not take it.
func WithDefensive() Option {
	return Option{func(o *options) error {
		o.defensive = true
		return nil
	}}
}

// triggerDepth is how deep the triggers of a connection may fire triggers:
// the last LimitTriggerDepth given, or SQLite's own limit.
func (o *options) triggerDepth() int {
	depth := math.MaxInt32
	for _, l := range o.limits {
		if Limit(l[0]) == LimitTriggerDepth {
			depth = l[1]
		}
	}
	return depth
}

// ruled says the options set rules on the connections: an authorizer,
// limits or defensive mode.
func (o *options) ruled() bool { return o.auth != nil || len(o.limits) > 0 || o.defensive }

// alone says the connections of the options never merge: they have an
// authorizer, which may refuse the statements of group commit, or a limit
// on the size of a statement's program, which fails a statement as out of
// memory.
func (o *options) alone() bool {
	if o.auth != nil {
		return true
	}
	for _, l := range o.limits {
		if Limit(l[0]) == LimitVDBEOp {
			return true
		}
	}
	return false
}

// setRules gives conn, set up and through its init, the limits, defensive
// mode and authorizer of the options. Every statement of conn is expired,
// so that each is prepared again under them, and its schema is read again,
// so that the limits on what a schema holds are checked.
func (o *options) setRules(conn *conn) error {
	c := conn.c
	for _, l := range o.limits {
		if _, err := c.SetLimit(l[0], l[1]); err != nil {
			return err
		}
	}
	if o.defensive {
		if err := c.SetDefensive(); err != nil {
			return fmt.Errorf("sqlite: defensive: %w", err)
		}
	}
	if err := c.SetAuthorizer(o.auth); err != nil {
		return err
	}
	for _, l := range o.limits {
		conn.limited = conn.limited || Limit(l[0]) == LimitLength || Limit(l[0]) == LimitSQLLength
	}
	if err := conn.superJournalFits(); err != nil {
		return err
	}
	// An init or the DSN may have attached a database whose schema SQLite
	// would read under the limits as empty, or not at all.
	for _, name := range c.AttachedSchemas() {
		if err := conn.schemaFits(name); err != nil {
			return err
		}
	}
	if err := c.ResetSchema(); err != nil {
		return err
	}
	conn.ruled = o.auth != nil
	return nil
}

// printBuf is SQLITE_PRINT_BUF_SIZE: SQLite builds a string of up to one
// byte less with no check of LimitLength.
const printBuf = 70

// superJournalFits says whether SQLite can name the super-journal of the
// connection under its LimitLength. To commit a transaction that holds two
// databases or more not in WAL mode, the main database included, it names
// one after the full path of the main database, 20 bytes longer, with
// "%.4c%s%.16c" (vdbeCommit). Past LimitLength the name is NULL, and the
// COMMIT fails with SQLITE_NOMEM. Whether a transaction will hold two such
// databases depends on what the SQL attaches and on journal modes it may
// change, so the floor holds for every connection with a file.
func (c *conn) superJournalFits() error {
	path := c.c.Filename("main")
	n := len(path) + 20
	if path == "" || n < printBuf || n < c.c.Limit(int(LimitLength)) {
		return nil
	}
	return fmt.Errorf("sqlite: LimitLength %d is under %d, the length of the path of the database (%d bytes) and 21: SQLite would fail the COMMIT of a transaction across databases", c.c.Limit(int(LimitLength)), n+1, len(path))
}

// schemaFits says SQLite reads the schema of the database attached to c as
// name whole under the limits of c. It reads it with SQL it builds (a
// SELECT of 42 bytes and the name between double quotes, and with
// sqlite_stat1 one of 40 bytes and the name between single quotes),
// which LimitSQLLength stops with an error, and which past LimitLength
// SQLite builds as nothing and reads as no schema at all: the tables of the
// database are missing, with no error, and a CREATE TABLE makes another
// table of a name the file has.
func (c *conn) schemaFits(name string) error {
	if !c.limited {
		return nil
	}
	sqlLen, length := c.c.Limit(int(LimitSQLLength)), c.c.Limit(int(LimitLength))
	for _, n := range []int{42 + len(name) + strings.Count(name, `"`), 40 + len(name) + strings.Count(name, "'")} {
		if n > sqlLen || n >= printBuf && n >= length {
			return fmt.Errorf("sqlite: the database attached as %q has a name too long for the limits (LimitLength %d, LimitSQLLength %d): SQLite would not read its schema", name, length, sqlLen)
		}
	}
	return nil
}

// errRuled is the error of what needs a database without an authorizer.
func errRuled(what string) error {
	return errors.New("sqlite: " + what + " needs a *sql.DB without an authorizer (WithAuthorizer): give it the program's own *sql.DB of the file")
}
