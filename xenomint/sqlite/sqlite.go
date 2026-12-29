/*
 * Copyright 2018 The CovenantSQL Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sqlite

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	sqlite3 "github.com/CovenantSQL/go-sqlite3-encrypt"

	"github.com/CovenantSQL/CovenantSQL/crypto/symmetric"
	"github.com/CovenantSQL/CovenantSQL/storage"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

const serializableDriver = "sqlite3-custom"

// deniedFuncs are the functions that would make the miners of a database diverge: random
// values, loaded code, memory addresses, the SQLite build and file layout, copies between
// attached databases, and the changes a connection has counted since it opened. The query
// sanitizer rejects most of them too, but only where sqlparser reaches; SQLite asks the
// authorizer wherever it compiles a function call, including column defaults, CHECK
// constraints, triggers and views. Other sqlite_* functions stay allowed, because ALTER TABLE
// runs SQLite's own sqlite_rename_*.
var deniedFuncs = map[string]bool{
	"random": true, "randomblob": true, "load_extension": true,
	"sqlite_version": true, "sqlite_source_id": true, "sqlite_compileoption_used": true,
	"sqlite_compileoption_get": true, "sqlite_offset": true, "total_changes": true,
	"fts3_tokenizer": true, "fts5_source_id": true, "sqlcipher_export": true,
}

// allowedPragmas are, with seqPragmas, the only PRAGMAs a query may use once the authorizer is
// installed: the table_info that SHOW is rewritten to. The DSN PRAGMAs run before that. Any other
// PRAGMA may report the build or the host, and some, like rekey and case_sensitive_like, act as
// soon as SQLite compiles them, even under EXPLAIN.
var allowedPragmas = map[string]bool{"table_info": true}

// seqPragmas may be set but not read, because clients can read a PRAGMA as a table.
var seqPragmas = map[string]bool{"user_version": true, "application_id": true}

func authorize(op int, arg1, arg2, db string) int {
	switch {
	case op == sqlite3.SQLITE_FUNCTION && deniedFuncs[strings.ToLower(arg2)],
		// FTS5 runs PRAGMA main.data_version to see writes of other connections. The value is
		// the connection's own; the table pragma_data_version cannot name a database.
		op == sqlite3.SQLITE_PRAGMA && !allowedPragmas[strings.ToLower(arg1)] &&
			!(seqPragmas[arg1] && arg2 != "") &&
			!(arg1 == "data_version" && arg2 == "" && db == "main"),
		// A query may only use its own database file. VACUUM attaches the database it writes.
		op == sqlite3.SQLITE_ATTACH,
		// Temporary objects last until the connection closes, which differs per miner. Creating
		// one inserts into the schema table of temp.
		op == sqlite3.SQLITE_INSERT && db == "temp",
		// A connection plans queries, and so orders rows, with the statistics it has loaded.
		// ANALYZE creates this table first, even in an empty database.
		op == sqlite3.SQLITE_CREATE_TABLE && arg1 == "sqlite_stat1":
		return sqlite3.SQLITE_DENY
	}
	return sqlite3.SQLITE_OK
}

func init() {
	decryptFunc := func(in, pass, salt []byte) (out []byte, err error) {
		out, err = symmetric.DecryptWithPassword(in, pass, salt)
		return
	}

	sleepFunc := func(t int64) int64 {
		log.Info("sqlite func sleep start")
		time.Sleep(time.Duration(t))
		log.Info("sqlite func sleep end")
		return t
	}

	regCustomFunc := func(c *sqlite3.SQLiteConn) (err error) {
		c.RegisterAuthorizer(authorize)
		if err = c.RegisterFunc("sleep", sleepFunc, true); err != nil {
			return
		}
		if err = c.RegisterFunc("decrypt", decryptFunc, true); err != nil {
			return
		}
		return
	}

	// Each query runs as one statement, so that what SQLite runs is the statement the query
	// sanitizer checked; SQLite and sqlparser may split a script differently.
	sql.Register(serializableDriver, &sqlite3.SQLiteDriver{
		SingleStatement: true,
		ConnectHook: func(c *sqlite3.SQLiteConn) (err error) {
			if err = regCustomFunc(c); err != nil {
				return
			}
			return
		},
	})
}

// SQLite3 is the sqlite3 implementation of the xenomint/interfaces.Storage interface.
type SQLite3 struct {
	filename string
	reader   *sql.DB
	writer   *sql.DB
	seq      uint64
}

// NewSqlite returns a new SQLite3 instance attached to filename.
func NewSqlite(filename string) (s *SQLite3, err error) {
	var (
		instance = &SQLite3{filename: filename}
		dsn      *storage.DSN
	)

	if dsn, err = storage.NewDSN(filename); err != nil {
		return
	}
	// Every replica of a database executes the same queries, so none of them may
	// see the current time: 'now' in any form gives NULL.
	dsn.AddParam("vfs", "nocurrenttime")
	// FTS5 keeps parts of its shadow tables in memory, so after a direct write to them a query
	// gives other results on a miner that was restarted since.
	dsn.AddParam("_defensive", "1")

	dsn.AddParam("_journal_mode", "WAL")
	readerDSN := dsn.Clone()
	readerDSN.AddParam("_query_only", "on")

	if instance.reader, err = sql.Open(serializableDriver, readerDSN.Format()); err != nil {
		return
	}
	if instance.writer, err = sql.Open(serializableDriver, dsn.Format()); err != nil {
		return
	}
	// The first connection to a new file changes its journal mode, which fails if others connect
	// at the same time.
	if err = instance.writer.Ping(); err != nil {
		_ = instance.Close()
		return
	}
	if instance.seq, err = readSeq(dsn.Format()); err != nil {
		_ = instance.Close()
		return
	}
	s = instance
	return
}

// readSeq reads the sequence with a connection that has no authorizer. A new file has the sequence 0.
func readSeq(dsn string) (seq uint64, err error) {
	var (
		db        *sql.DB
		low, high int32
	)
	if db, err = sql.Open("sqlite3", dsn); err != nil {
		return
	}
	defer func() {
		_ = db.Close()
	}()
	if err = db.QueryRow("PRAGMA user_version").Scan(&low); err != nil {
		return
	}
	if err = db.QueryRow("PRAGMA application_id").Scan(&high); err != nil {
		return
	}
	return uint64(uint32(high))<<32 | uint64(uint32(low)), nil
}

// StoreSeq changes the sequence from last to seq as a part of tx. It is in the header of the database
// file, where clients cannot see it, unlike a table: its low half is the user_version, its high half
// the application_id.
func StoreSeq(tx *sql.Tx, last, seq uint64) (err error) {
	if seq>>32 != last>>32 {
		if _, err = tx.Exec(fmt.Sprintf("PRAGMA application_id = %d", int32(seq>>32))); err != nil {
			return
		}
	}
	if seq != last {
		_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", int32(seq)))
	}
	return
}

// Reader implements Reader method of the xenomint/interfaces.Storage interface.
func (s *SQLite3) Reader() *sql.DB {
	return s.reader
}

// Writer implements Writer method of the xenomint/interfaces.Storage interface.
func (s *SQLite3) Writer() *sql.DB {
	return s.writer
}

// Seq implements Seq method of the xenomint/interfaces.Storage interface.
func (s *SQLite3) Seq() uint64 {
	return s.seq
}

// Close implements Close method of the xenomint/interfaces.Storage interface.
func (s *SQLite3) Close() (err error) {
	if err = s.reader.Close(); err != nil {
		return
	}
	if err = s.writer.Close(); err != nil {
		return
	}
	return
}
