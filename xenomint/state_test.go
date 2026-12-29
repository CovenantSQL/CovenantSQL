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

package xenomint

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite3 "github.com/CovenantSQL/go-sqlite3-encrypt"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
	xi "github.com/CovenantSQL/CovenantSQL/xenomint/interfaces"
	xs "github.com/CovenantSQL/CovenantSQL/xenomint/sqlite"
)

var (
	nodeID = proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000")
)

// blockOf returns a block with one request, which its producer executed at offset.
func blockOf(req *types.Request, offset uint64) *types.Block {
	return &types.Block{QueryTxs: []*types.QueryAsTx{{
		Request: req,
		Response: &types.SignedResponseHeader{
			ResponseHeader: types.ResponseHeader{LogOffset: offset},
		},
	}}}
}

// keptWrites keeps the writes of a miner by their offset, as the chain does in LevelDB.
type keptWrites map[uint64]*types.QueryAsTx

func (k keptWrites) keep(req *types.Request, resp *types.Response) (drop func() error, err error) {
	k[resp.Header.LogOffset] = &types.QueryAsTx{Request: req, Response: &resp.Header}
	return func() error {
		delete(k, resp.Header.LogOffset)
		return nil
	}, nil
}

// block returns a block with the writes below seq, which are no longer kept.
func (k keptWrites) block(seq uint64) *types.Block {
	b := &types.Block{}
	for offset := uint64(0); offset < seq; offset++ {
		if w, ok := k[offset]; ok {
			b.QueryTxs = append(b.QueryTxs, w)
			delete(k, offset)
		}
	}
	return b
}

func TestState(t *testing.T) {
	Convey("Given a chain state object", t, func() {
		var (
			id1          = proto.DatabaseID("db-x1")
			fl1          = path.Join(testingDataDir, fmt.Sprint(t.Name(), "x1"))
			fl2          = path.Join(testingDataDir, fmt.Sprint(t.Name(), "x2"))
			st1, st2     *State
			kept1        = keptWrites{}
			strg1, strg2 xi.Storage
			err          error
		)
		strg1, err = xs.NewSqlite(fmt.Sprint("file:", fl1))
		So(err, ShouldBeNil)
		So(strg1, ShouldNotBeNil)
		st1 = NewState(nodeID, strg1, kept1.keep)
		So(st1, ShouldNotBeNil)
		Reset(func() {
			// Clean database file after each pass
			err = st1.Close()
			So(err, ShouldBeNil)
			err = os.Remove(fl1)
			So(err, ShouldBeNil)
			err = os.Remove(fmt.Sprint(fl1, "-shm"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
			err = os.Remove(fmt.Sprint(fl1, "-wal"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
		})
		strg2, err = xs.NewSqlite(fmt.Sprint("file:", fl2))
		So(err, ShouldBeNil)
		So(strg1, ShouldNotBeNil)
		st2 = NewState(nodeID, strg2, nil)
		So(st1, ShouldNotBeNil)
		Reset(func() {
			// Clean database file after each pass
			err = st2.Close()
			So(err, ShouldBeNil)
			err = os.Remove(fl2)
			So(err, ShouldBeNil)
			err = os.Remove(fmt.Sprint(fl2, "-shm"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
			err = os.Remove(fmt.Sprint(fl2, "-wal"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
		})
		Convey("When storage is closed", func() {
			err = st1.Close()
			So(err, ShouldBeNil)
			Convey("The storage should report error for any incoming query", func() {
				var req = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`CREATE TABLE t1 (k INT, v TEXT, PRIMARY KEY(k))`),
				})
				_, _, err = st1.Query(req, true)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, "sql: database is closed")
			})
		})
		Convey("A zero time argument should be NULL at the producer and at a peer", func() {
			var (
				create = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`CREATE TABLE t1 (zero TEXT, epoch TEXT)`),
				})
				insert = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`INSERT INTO t1 VALUES (?, ?)`, time.Time{}, time.Unix(0, 0).UTC()),
				})
				read = buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT zero, epoch FROM t1`),
				})
				received = &types.Request{}
			)
			enc, err := utils.EncodeMsgPack(insert)
			So(err, ShouldBeNil)
			So(utils.DecodeMsgPack(enc.Bytes(), received), ShouldBeNil)
			for _, miner := range []struct {
				st     *State
				insert *types.Request
			}{{st1, insert}, {st2, received}} {
				_, _, err = miner.st.Query(create, true)
				So(err, ShouldBeNil)
				_, _, err = miner.st.Query(miner.insert, true)
				So(err, ShouldBeNil)
				_, resp, err := miner.st.Query(read, true)
				So(err, ShouldBeNil)
				So(resp.Payload.Rows, ShouldResemble, []types.ResponseRow{
					{Values: []interface{}{nil, "1970-01-01 00:00:00+00:00"}},
				})
			}
		})
		Convey("SHOW should take the table name as a name, not as SQL", func() {
			var (
				// "name" is also a column of sqlite_master.
				names = []string{"a b", `q"d`, "s'q", "[b]", "name"}
				qs    = []types.Query{buildQuery(`CREATE TABLE r (k INT)`)}
				read  = func(q string) []types.ResponseRow {
					_, resp, err := st1.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(q),
					}), true)
					So(err, ShouldBeNil)
					return resp.Payload.Rows
				}
			)
			for _, n := range names {
				qs = append(qs,
					buildQuery(fmt.Sprintf("CREATE TABLE `%s` (k INT)", n)),
					buildQuery(fmt.Sprintf("CREATE INDEX `i%s` ON `%s` (k)", n, n)),
				)
			}
			_, _, err = st1.Query(buildRequest(types.WriteQuery, qs), true)
			So(err, ShouldBeNil)

			Convey("So a name cannot end PRAGMA table_info and run another statement", func() {
				_, _, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery("DESC `r); INSERT INTO r VALUES (1); --`"),
				}), true)
				So(err, ShouldBeNil)
				So(read(`SELECT k FROM r`), ShouldBeEmpty)
			})
			Convey("So a name cannot end the string and match every table", func() {
				So(read("SHOW CREATE TABLE `x\" OR 1=1 --`"), ShouldBeEmpty)
			})
			for _, n := range names {
				Convey("And every SHOW form should find the table "+n, func() {
					id := "`" + n + "`"
					for _, q := range []string{"SHOW TABLE ", "DESC ", "SHOW COLUMNS FROM "} {
						rows := read(q + id)
						So(rows, ShouldHaveLength, 1)
						So(fmt.Sprintf("%s", rows[0].Values[1]), ShouldEqual, "k")
					}
					rows := read("SHOW CREATE TABLE " + id)
					So(rows, ShouldHaveLength, 1)
					So(fmt.Sprintf("%s", rows[0].Values[0]), ShouldEqual, fmt.Sprintf("CREATE TABLE %s (k INT)", id))
					rows = read("SHOW INDEX FROM TABLE " + id)
					So(rows, ShouldHaveLength, 1)
					So(fmt.Sprintf("%s", rows[0].Values[0]), ShouldEqual, "i"+n)
				})
			}
		})
		Convey("A query should run only as the one statement the sanitizer checked", func() {
			var (
				setup = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`CREATE TABLE t (a TEXT)`),
					buildQuery(`CREATE TABLE r (v INT)`),
				})
				count = func(st *State, q string) interface{} {
					_, resp, err := st.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(q),
					}), true)
					So(err, ShouldBeNil)
					return resp.Payload.Rows[0].Values[0]
				}
			)
			_, _, err = st1.Query(setup, true)
			So(err, ShouldBeNil)
			_, _, err = st2.Query(setup, false)
			So(err, ShouldBeNil)

			// sqlparser also finds two statements in the first, so the sanitizer refuses it. In the
			// second, sqlparser reads a string after "#p(" in the EXPLAIN tail it skips, while
			// SQLite reads the parameter "#p(')", which takes the argument, and a second statement,
			// so only the driver refuses it. The INSERT adds a constant, because the authorizer
			// already denies random().
			for _, q := range []string{
				`create index i on t(a) where a = 'x;select 2 --'; insert into r values(1)`,
				`explain select #p('); insert into r values(1) --'`,
			} {
				for _, qt := range []types.QueryType{types.WriteQuery, types.ReadQuery} {
					_, _, err = st1.Query(buildRequest(qt, []types.Query{buildQuery(q, 1)}), true)
					So(err, ShouldWrap, sqlite3.ErrMultipleStatements)
				}
				So(st2.ReplayBlock(blockOf(
					buildRequest(types.WriteQuery, []types.Query{buildQuery(q, 1)}), st2.Seq(),
				)), ShouldWrap, sqlite3.ErrMultipleStatements)
			}
			for _, st := range []*State{st1, st2} {
				So(count(st, `SELECT count(*) FROM r`), ShouldEqual, int64(0))
				So(count(st, `SELECT count(*) FROM sqlite_master WHERE name = 'i'`), ShouldEqual, int64(0))
			}
			// One statement may still end with a semicolon.
			_, _, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
				buildQuery(`INSERT INTO r VALUES (1);`),
			}), true)
			So(err, ShouldBeNil)
			So(count(st1, `SELECT count(*) FROM r;`), ShouldEqual, int64(1))
		})
		Convey("sqlparser should read these as SQLite does", func() {
			var (
				rows  []types.ResponseRow
				query = func(qt types.QueryType, q string) (rows []types.ResponseRow, err error) {
					var resp *types.Response
					if _, resp, err = st1.Query(buildRequest(qt, []types.Query{buildQuery(q)}), true); err == nil {
						rows = resp.Payload.Rows
					}
					return
				}
			)
			_, err = query(types.WriteQuery, `CREATE TABLE t (a TEXT)`)
			So(err, ShouldBeNil)
			Convey("A semicolon in a string does not end the CREATE INDEX or EXPLAIN tail it skips", func() {
				_, err = query(types.WriteQuery, `create index i on t(a) where a = 'x;select 2 --'`)
				So(err, ShouldBeNil)
				rows, err = query(types.ReadQuery, `SELECT count(*) FROM sqlite_master WHERE name = 'i'`)
				So(err, ShouldBeNil)
				So(rows[0].Values[0], ShouldEqual, int64(1))
				_, err = query(types.ReadQuery, `EXPLAIN SELECT 'a;select 2 --'`)
				So(err, ShouldBeNil)
			})
			Convey("A FLOAT(p) column is parsed, so a string default with a semicolon is kept", func() {
				_, err = query(types.WriteQuery, `create table f (a float(24) default 'a;b', b INT)`)
				So(err, ShouldBeNil)
				_, err = query(types.WriteQuery, `INSERT INTO f (b) VALUES (1)`)
				So(err, ShouldBeNil)
				rows, err = query(types.ReadQuery, `SELECT a FROM f`)
				So(err, ShouldBeNil)
				So(fmt.Sprintf("%s", rows[0].Values[0]), ShouldEqual, "a;b")
			})
			Convey("A FLOAT(p) column is parsed, so its default is checked", func() {
				_, err = query(types.WriteQuery, `create table g (a float(24) default current_timestamp)`)
				So(err, ShouldWrap, ErrStatefulQueryParts)
			})
			Convey("/*! is a comment like any other", func() {
				rows, err = query(types.ReadQuery, `select /*! random(), */ 1`)
				So(err, ShouldBeNil)
				So(rows[0].Values, ShouldResemble, []interface{}{int64(1)})
			})
			Convey("// does not start a comment", func() {
				_, err = query(types.ReadQuery, `select 1 //**/ random()`)
				So(err, ShouldWrap, ErrStatefulQueryParts)
			})
			Convey("# does not start a comment", func() {
				_, _, _, err = convertQueryAndBuildArgs(`explain select #p; select 2`, nil)
				So(err, ShouldWrap, sqlite3.ErrMultipleStatements)
			})
		})
		Convey("A read that fails while it returns rows should report the error", func() {
			for _, vals := range []string{"(-9223372036854775808)", "(1), (-9223372036854775808)"} {
				_, _, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`DROP TABLE IF EXISTS n`),
					buildQuery(`CREATE TABLE n (a INT)`),
					buildQuery(`INSERT INTO n VALUES ` + vals),
				}), true)
				So(err, ShouldBeNil)
				_, _, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT abs(a) FROM n`),
				}), true)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldContainSubstring, "integer overflow")
			}
		})
		Convey("When a basic KV table is created", func() {
			var (
				values = [][]interface{}{
					{int64(1), []byte("v1")},
					{int64(2), []byte("v2")},
					{int64(3), []byte("v3")},
					{int64(4), []byte("v4")},
				}
				req = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`CREATE TABLE t1 (k INT, v TEXT, PRIMARY KEY(k))`),
				})
				resp *types.Response
			)
			_, resp, err = st1.Query(req, true)
			So(err, ShouldBeNil)
			So(resp, ShouldNotBeNil)
			kept1.block(st1.Seq())
			_, resp, err = st2.Query(req, false)
			So(err, ShouldBeNil)
			So(resp, ShouldNotBeNil)
			Convey("The state should not change after attempted writing in read query", func() {
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, 1, "v1"),
					buildQuery(`SELECT v FROM t1 WHERE k=?`, 1),
				}), true)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldContainSubstring, "attempt to write a readonly database")
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT v FROM t1 WHERE k=?`, 1),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Header.RowCount, ShouldEqual, 0)
			})
			Convey("The state should report invalid request with unknown query type", func() {
				req = buildRequest(types.QueryType(0xff), []types.Query{
					buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[0]...),
				})
				_, resp, err = st1.Query(req, true)
				So(err, ShouldEqual, ErrInvalidRequest)
				So(resp, ShouldBeNil)
				err = st1.ReplayBlock(blockOf(req, st1.Seq()))
				So(err, ShouldWrap, ErrInvalidRequest)
			})
			Convey("The state should report error on malformed queries", func() {
				_, resp, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`XXXXXX INTO t1 (k, v) VALUES (?, ?)`, values[0]...),
				}), true)
				So(err, ShouldNotBeNil)
				So(resp, ShouldBeNil)
				st1.Stat(id1)
				err = st1.ReplayBlock(blockOf(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`XXXXXX INTO t1 (k, v) VALUES (?, ?)`, values[0]...),
				}), st1.Seq()))
				So(err, ShouldNotBeNil)
				_, resp, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`INSERT INTO t2 (k, v) VALUES (?, ?)`, values[0]...),
				}), true)
				So(err, ShouldNotBeNil)
				So(resp, ShouldBeNil)
				st1.Stat(id1)
				err = st1.ReplayBlock(blockOf(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`INSERT INTO t2 (k, v) VALUES (?, ?)`, values[0]...),
				}), st1.Seq()))
				So(err, ShouldNotBeNil)
				st1.Stat(id1)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`XXXXXX v FROM t1`),
				}), true)
				So(err, ShouldNotBeNil)
				So(resp, ShouldBeNil)
				st1.Stat(id1)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT v FROM t2`),
				}), true)
				So(err, ShouldNotBeNil)
				So(resp, ShouldBeNil)
				st1.Stat(id1)
			})
			Convey("The state should work properly with reading/writing queries", func() {
				_, resp, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`INSERT INTO "t1" ("k", "v") VALUES (?, ?)`, values[0]...),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Header.RowCount, ShouldEqual, 0)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT "v" FROM "t1" WHERE "k"=?`, values[0][0]),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Header.RowCount, ShouldEqual, 1)
				So(resp.Payload, ShouldResemble, types.ResponsePayload{
					Columns:   []string{"v"},
					DeclTypes: []string{"TEXT"},
					Rows:      []types.ResponseRow{{Values: values[0][1:]}},
				})
				st1.Stat(id1)

				_, resp, err = st1.Query(buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`INSERT INTO t1 ("k", "v") VALUES (?, ?)`, values[1]...),
					buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[2]...),
					buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[3]...),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Header.RowCount, ShouldEqual, 0)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT v FROM t1`),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Header.RowCount, ShouldEqual, 4)
				So(resp.Payload, ShouldResemble, types.ResponsePayload{
					Columns:   []string{"v"},
					DeclTypes: []string{"TEXT"},
					Rows: []types.ResponseRow{
						{Values: values[0][1:]},
						{Values: values[1][1:]},
						{Values: values[2][1:]},
						{Values: values[3][1:]},
					},
				})
				st1.Stat(id1)

				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT * FROM t1`),
				}), true)
				So(err, ShouldBeNil)
				So(resp.Payload, ShouldResemble, types.ResponsePayload{
					Columns:   []string{"k", "v"},
					DeclTypes: []string{"INT", "TEXT"},
					Rows: []types.ResponseRow{
						{Values: values[0][:]},
						{Values: values[1][:]},
						{Values: values[2][:]},
						{Values: values[3][:]},
					},
				})
				st1.Stat(id1)

				// Test show statements
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SHOW TABLE t1`),
				}), true)
				So(err, ShouldBeNil)
				So(resp, ShouldNotBeNil)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SHOW CREATE TABLE t1`),
				}), true)
				So(err, ShouldBeNil)
				So(resp, ShouldNotBeNil)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SHOW INDEX FROM TABLE t1`),
				}), true)
				So(err, ShouldBeNil)
				So(resp, ShouldNotBeNil)
				_, resp, err = st1.Query(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SHOW TABLES`),
				}), true)
				So(err, ShouldBeNil)
				So(resp, ShouldNotBeNil)
				st1.Stat(id1)
			})
			Convey("The state should skip read query while replaying", func() {
				err = st1.ReplayBlock(blockOf(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT * FROM t1`),
				}), st1.Seq()))
				So(err, ShouldBeNil)
			})
			Convey("The state should be reproducible in another instance", func() {
				var (
					reqs = []*types.Request{
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[0]...),
						}),
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[1]...),
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[2]...),
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[3]...),
						}),
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`DELETE FROM t1 WHERE k=?`, values[2][0]),
						}),
					}
				)
				for i := range reqs {
					_, resp, err = st1.Query(reqs[i], true)
					So(err, ShouldBeNil)
					So(resp, ShouldNotBeNil)
					// Execute on st2 as a follower
					_, _, err = st2.Query(reqs[i], false)
					So(err, ShouldBeNil)
				}
				// Should be in same state
				for i := range values {
					var resp1, resp2 *types.Response
					req = buildRequest(types.ReadQuery, []types.Query{
						buildQuery(`SELECT v FROM t1 WHERE k=?`, values[i][0]),
					})
					_, resp1, err = st1.Query(req, true)
					So(err, ShouldBeNil)
					So(resp1, ShouldNotBeNil)
					_, resp2, err = st2.Query(req, true)
					So(err, ShouldBeNil)
					So(resp2, ShouldNotBeNil)
					So(resp1.Payload, ShouldResemble, resp2.Payload)
				}
			})
			Convey("When queries are committed to blocks on state instance #1", func() {
				var (
					reqs = []*types.Request{
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[0]...),
						}),
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[1]...),
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[2]...),
							buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?)`, values[3]...),
						}),
						buildRequest(types.WriteQuery, []types.Query{
							buildQuery(`DELETE FROM t1 WHERE k=?`, values[2][0]),
						}),
					}

					cmtpos = 0
					cmtps  = []int{1, len(reqs) - 1}
					blocks = make([]*types.Block, len(cmtps))
				)
				for i := range reqs {
					var resp *types.Response
					_, resp, err = st1.Query(reqs[i], true)
					So(err, ShouldBeNil)
					So(resp, ShouldNotBeNil)
					// Commit block if matches the next commit point
					if cmtpos < len(cmtps) && i == cmtps[cmtpos] {
						blocks[cmtpos] = kept1.block(st1.Seq())
						cmtpos++
					}
				}
				Convey(
					"The state should report missing parent while replaying later block first",
					func() {
						err = st2.ReplayBlock(blocks[len(blocks)-1])
						So(err, ShouldEqual, ErrMissingParent)
					},
				)
				Convey(
					"The state should report conflict error while replaying modified query",
					func() {
						// Execute on st2 as a follower first
						for _, v := range blocks {
							for _, w := range v.QueryTxs {
								_, _, err = st2.Query(w.Request, false)
								So(err, ShouldBeNil)
							}
						}
						// Try to replay modified block #0
						var blockx = &types.Block{
							QueryTxs: []*types.QueryAsTx{
								{
									Request: &types.Request{
										Header: types.SignedRequestHeader{
											RequestHeader: types.RequestHeader{
												QueryType: types.WriteQuery,
											},
											DefaultHashSignVerifierImpl: verifier.DefaultHashSignVerifierImpl{
												DataHash: [32]byte{
													0, 0, 0, 0, 0, 0, 0, 1,
													0, 0, 0, 0, 0, 0, 0, 1,
													0, 0, 0, 0, 0, 0, 0, 1,
													0, 0, 0, 0, 0, 0, 0, 1,
												},
											},
										},
									},
									Response: &types.SignedResponseHeader{
										ResponseHeader: types.ResponseHeader{
											LogOffset: blocks[0].QueryTxs[0].Response.LogOffset,
										},
									},
								},
							},
						}
						// modify response offset
						blockx.QueryTxs[0].Response.ResponseHeader.LogOffset = 10000
						err = st2.ReplayBlock(blockx)
						So(err, ShouldWrap, ErrMissingParent)
					},
				)
				Convey(
					"The state should be reproducible with block replaying in empty instance #2",
					func() {
						// BPBlock replaying
						for i := range blocks {
							err = st2.ReplayBlock(blocks[i])
							So(err, ShouldBeNil)
						}
						// Should be in same state
						for i := range values {
							var resp1, resp2 *types.Response
							req = buildRequest(types.ReadQuery, []types.Query{
								buildQuery(`SELECT v FROM t1 WHERE k=?`, values[i][0]),
							})
							_, resp1, err = st1.Query(req, true)
							So(err, ShouldBeNil)
							So(resp1, ShouldNotBeNil)
							_, resp2, err = st2.Query(req, true)
							So(err, ShouldBeNil)
							So(resp2, ShouldNotBeNil)
							So(resp1.Payload, ShouldResemble, resp2.Payload)
						}
					},
				)
				Convey(
					"The state should be reproducible with block replaying in synchronized"+
						" instance #2",
					func() {
						// Execute on st2 as a follower first
						for _, v := range blocks {
							for _, w := range v.QueryTxs {
								_, _, err = st2.Query(w.Request, false)
								So(err, ShouldBeNil)
							}
						}
						// BPBlock replaying
						for i := range blocks {
							err = st2.ReplayBlock(blocks[i])
							So(err, ShouldBeNil)
						}
						// Should be in same state
						for i := range values {
							var resp1, resp2 *types.Response
							req = buildRequest(types.ReadQuery, []types.Query{
								buildQuery(`SELECT v FROM t1 WHERE k=?`, values[i][0]),
							})
							_, resp1, err = st1.Query(req, true)
							So(err, ShouldBeNil)
							So(resp1, ShouldNotBeNil)
							_, resp2, err = st2.Query(req, true)
							So(err, ShouldBeNil)
							So(resp2, ShouldNotBeNil)
							So(resp1.Payload, ShouldResemble, resp2.Payload)
						}
					},
				)
			})
		})
	})
}

func TestConvertQueryAndBuildArgs(t *testing.T) {
	Convey("Test query rewrite and sanitizer", t, func() {
		var (
			sanitizedQuery string
			sanitizedArgs  []interface{}
			err            error
		)

		// show tables query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SHOW TABLES", []types.NamedArg{})
		So(sanitizedQuery, ShouldContainSubstring, "sqlite_master")
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// show index query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SHOW INDEX FROM TABLE a", []types.NamedArg{})
		So(sanitizedQuery, ShouldContainSubstring, "sqlite_master")
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// show create table query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SHOW CREATE TABLE a", []types.NamedArg{})
		So(sanitizedQuery, ShouldContainSubstring, "sqlite_master")
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// desc table query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"DESC a", []types.NamedArg{})
		So(sanitizedQuery, ShouldContainSubstring, "table_info")
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// ddl query
		ddlQuery := "CREATE TABLE test (test int)"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// ddl query
		ddlQuery = "CREATE VIRTUAL TABLE test USING xxfunc(foo bar)"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// ddl query
		ddlQuery = "CREATE VIRTUAL TABLE papers USING fts3(author, document, tokenize=porter)"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// ddl query
		ddlQuery = "CREATE VIRTUAL TABLE papers USING fts3()"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// ddl query
		ddlQuery = "CREATE VIRTUAL TABLE mail USING fts3(subject VARCHAR(256) NOT NULL, body TEXT CHECK(length(body)<10240))"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)
		So(err, ShouldBeNil)

		// test invalid query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"CREATE 1", []types.NamedArg{})
		So(err, ShouldNotBeNil)

		// contains stateful query parts, create table with default current_timestamp
		ddlQuery = "CREATE TABLE test (test datetime default current_timestamp)"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrStatefulQueryParts)

		// contains stateful query parts, using time expression
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT current_timestamp", []types.NamedArg{})
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrStatefulQueryParts)

		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT current_date", []types.NamedArg{})
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrStatefulQueryParts)

		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT current_time", []types.NamedArg{})
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrStatefulQueryParts)

		// contains stateful query parts, using random function
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT random()", []types.NamedArg{})
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrStatefulQueryParts)

		// contains stateful query parts, using the current time in date functions
		for _, q := range []string{
			"SELECT date('now')",
			"SELECT unixepoch('now')",
			"SELECT unixepoch('2000-01-01', 'localtime')",
			"SELECT timediff('now', '2000-01-01')",
		} {
			sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
				q, []types.NamedArg{})
			So(err, ShouldWrap, ErrStatefulQueryParts)
		}

		// counterpart with a fixed time
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT unixepoch('2000-01-01'), timediff('2000-01-02', '2000-01-01')", []types.NamedArg{})
		So(err, ShouldBeNil)

		// one statement per query, which may end with a semicolon
		_, _, _, err = convertQueryAndBuildArgs("SELECT 1; SELECT func(); SELECT * FROM a", nil)
		So(err, ShouldWrap, sqlite3.ErrMultipleStatements)
		sanitizedQuery, _, _, err = convertQueryAndBuildArgs("SELECT * FROM a;", nil)
		So(err, ShouldBeNil)
		So(sanitizedQuery, ShouldEqual, "SELECT * FROM a;")

		// counterpart to prove successful parsing of normal query
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT count(*) FROM enrondata1 WHERE content MATCH 'linux'", []types.NamedArg{})
		So(err, ShouldBeNil)

		// counterpart with args
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"SELECT ?", []types.NamedArg{{Value: "1"}})
		So(err, ShouldBeNil)
		So(sanitizedArgs, ShouldHaveLength, 1)

		// counterpart with valid default value of column definition
		ddlQuery = "CREATE TABLE test (test int default 1)"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, []types.NamedArg{})
		So(err, ShouldBeNil)
		So(sanitizedQuery, ShouldEqual, ddlQuery)
		So(sanitizedArgs, ShouldHaveLength, 0)

		// invalid table name to create
		ddlQuery = "CREATE TABLE sqlite_test (test int)"
		_, _, _, err = convertQueryAndBuildArgs(
			ddlQuery, nil)
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrInvalidTableName)

		// invalid table name to drop
		ddlQuery = "DROP TABLE sqlite_test"
		_, _, _, err = convertQueryAndBuildArgs(
			ddlQuery, nil)
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrInvalidTableName)

		// invalid table name to alter
		ddlQuery = "ALTER TABLE sqlite_test RENAME TO normal"
		_, _, _, err = convertQueryAndBuildArgs(
			ddlQuery, nil)
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrInvalidTableName)

		ddlQuery = "ALTER TABLE test RENAME TO sqlite_test"
		_, _, _, err = convertQueryAndBuildArgs(
			ddlQuery, nil)
		So(err, ShouldNotBeNil)
		So(err, ShouldWrap, ErrInvalidTableName)

		// SQLite would stop reading the rewritten query at the NUL
		_, _, _, err = convertQueryAndBuildArgs("DESC `t\x00`", nil)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "NUL")

		// valid counterpart of alter statement
		ddlQuery = "ALTER TABLE test RENAME to test2"
		sanitizedQuery, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			ddlQuery, nil)
		So(err, ShouldBeNil)
		So(sanitizedQuery, ShouldEqual, ddlQuery)

		// other SQL that merely contains the keywords of transaction statements is checked
		for _, q := range []string{
			"INSERT INTO t VALUES (random()) -- commit",
			"INSERT INTO t VALUES (random(), 'begin')",
			"INSERT INTO t (commit_time) VALUES (random())",
		} {
			_, _, _, err = convertQueryAndBuildArgs(q, nil)
			So(err, ShouldWrap, ErrStatefulQueryParts)
		}
		_, sanitizedArgs, _, err = convertQueryAndBuildArgs(
			"INSERT INTO t (commit_time) VALUES (?)", []types.NamedArg{{Value: 1}})
		So(err, ShouldBeNil)
		So(sanitizedArgs, ShouldHaveLength, 1)

		// a request is one transaction, so it cannot hold transaction statements, and sqlparser
		// cannot parse triggers, whose body is between BEGIN and END
		for _, q := range []string{"BEGIN", "commit", "Rollback;", " BEGIN TRANSACTION ", "COMMIT TRANSACTION;",
			"BEGIN IMMEDIATE", "begin exclusive transaction;", "BEGIN /* trace */ IMMEDIATE TRANSACTION;",
			"COMMIT; -- done", "BEGIN TRANSACTION tx1;", "END", "ROLLBACK TRANSACTION \"t x\"",
			"SAVEPOINT sp", "RELEASE sp", "ROLLBACK TO sp",
			"BEGIN; INSERT INTO t VALUES (1)",
			"COMMIT; -- done\nINSERT INTO t VALUES (random())",
			"COMMIT /* a */; INSERT INTO t VALUES (random()) /* b */",
			"CREATE TRIGGER tr AFTER INSERT ON t BEGIN UPDATE t SET a = 1; END",
		} {
			_, _, _, err = convertQueryAndBuildArgs(q, nil)
			So(err, ShouldNotBeNil)
		}
	})
}

func TestSerializableState(t *testing.T) {
	Convey("Given a serialzable state", t, func() {
		var (
			filePath = path.Join(testingDataDir, t.Name())
			state    *State
			storage  xi.Storage
			err      error
		)
		storage, err = xs.NewSqlite(fmt.Sprint("file:", filePath))
		So(err, ShouldBeNil)
		So(storage, ShouldNotBeNil)
		state = NewState(nodeID, storage, nil)
		So(state, ShouldNotBeNil)
		Reset(func() {
			// Clean database file after each pass
			err = state.Close()
			So(err, ShouldBeNil)
			err = os.Remove(filePath)
			So(err, ShouldBeNil)
			err = os.Remove(fmt.Sprint(filePath, "-shm"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
			err = os.Remove(fmt.Sprint(filePath, "-wal"))
			So(err == nil || os.IsNotExist(err), ShouldBeTrue)
		})
		Convey("When a basic KV table is created", func() {
			var (
				req = buildRequest(types.WriteQuery, []types.Query{
					buildQuery(`CREATE TABLE t1 (k INT, v TEXT, PRIMARY KEY(k))`),
				})
				resp *types.Response
			)
			_, resp, err = state.Query(req, true)
			So(err, ShouldBeNil)
			So(resp, ShouldNotBeNil)
			Convey("The state should keep consistent with committed transaction", func(c C) {
				var (
					count         = 1000
					insertQueries = make([]types.Query, count)
					deleteQueries = make([]types.Query, count)
					iReq, dReq    *types.Request
				)
				for i := 0; i < count; i++ {
					insertQueries[i] = buildQuery(
						`INSERT INTO t1(k, v) VALUES (?, ?)`, i, fmt.Sprintf("v%d", i),
					)
					deleteQueries[i] = buildQuery(`DELETE FROM t1 WHERE k=?`, i)
				}
				iReq = buildRequest(types.WriteQuery, insertQueries)
				dReq = buildRequest(types.WriteQuery, deleteQueries)

				var (
					wg          = &sync.WaitGroup{}
					ctx, cancel = context.WithCancel(context.Background())
				)
				defer func() {
					cancel()
					wg.Wait()
				}()
				wg.Add(1)
				go func() {
					defer wg.Done()
					var (
						resp *types.Response
						err  error
					)
					for {
						_, resp, err = state.Query(iReq, true)
						c.So(err, ShouldBeNil)
						_, _ = c.Printf("insert affected rows: %d\n", resp.Header.AffectedRows)
						_, resp, err = state.Query(dReq, true)
						c.So(err, ShouldBeNil)
						_, _ = c.Printf("delete affected rows: %d\n", resp.Header.AffectedRows)
						select {
						case <-ctx.Done():
							return
						default:
						}
					}
				}()

				for i := 0; i < count; i++ {
					_, resp, err = state.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(`SELECT COUNT(1) AS cnt FROM t1`),
					}), true)
					So(reflect.DeepEqual(resp.Payload, types.ResponsePayload{
						Columns:   []string{"cnt"},
						DeclTypes: []string{""},
						Rows:      []types.ResponseRow{{Values: []interface{}{int64(0)}}},
					}) || reflect.DeepEqual(resp.Payload, types.ResponsePayload{
						Columns:   []string{"cnt"},
						DeclTypes: []string{""},
						Rows:      []types.ResponseRow{{Values: []interface{}{int64(count)}}},
					}), ShouldBeTrue)
					_, _ = Printf("index = %d, count = %v\n", i, resp)
				}
			})
			Convey("The state should see changes", FailureContinues, func(c C) {
				// Build transaction query
				var (
					count   = 1000
					queries = make([]types.Query, count)
					req     *types.Request
				)
				for i := 0; i < count; i++ {
					queries[i] = buildQuery(
						`INSERT INTO t1(k, v) VALUES (?, ?)`, i, fmt.Sprintf("v%d", i),
					)
				}
				req = buildRequest(types.WriteQuery, queries)
				var _, resp, err = state.Query(req, true)
				c.So(err, ShouldBeNil)
				c.So(resp.Header.RowCount, ShouldEqual, 0)

				// Test isolation level
				for i := 0; i < count; i++ {
					_, resp, err = state.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(`SELECT COUNT(1) AS cnt FROM t1`),
					}), true)
					So(resp.Payload, ShouldResemble, types.ResponsePayload{
						Columns:   []string{"cnt"},
						DeclTypes: []string{""},
						Rows:      []types.ResponseRow{{Values: []interface{}{int64(count)}}},
					})
				}

				req = buildRequest(types.WriteQuery, []types.Query{
					buildQuery("DELETE FROM t1"),
				})
				_, resp, err = state.Query(req, true)
				c.So(err, ShouldBeNil)
			})
			Convey("The state should not see changes because of failure query content", FailureContinues, func(c C) {
				// Build transaction query
				var (
					count   = 1000
					queries = make([]types.Query, count+1)
					req     *types.Request
				)
				for i := 0; i < count; i++ {
					queries[i] = buildQuery(
						`INSERT INTO t1(k, v) VALUES (?, ?)`, i, fmt.Sprintf("v%d", i),
					)
				}
				queries[count] = buildQuery(`HAHA`)
				req = buildRequest(types.WriteQuery, queries)
				var _, resp, err = state.Query(req, true)
				c.So(err, ShouldNotBeNil)

				// Test isolation level
				for i := 0; i < count; i++ {
					_, resp, err = state.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(`SELECT COUNT(1) AS cnt FROM t1`),
					}), true)
					So(resp.Payload, ShouldResemble, types.ResponsePayload{
						Columns:   []string{"cnt"},
						DeclTypes: []string{""},
						Rows:      []types.ResponseRow{{Values: []interface{}{int64(0)}}},
					})
				}

				req = buildRequest(types.WriteQuery, []types.Query{
					buildQuery("DELETE FROM t1"),
				})
				_, resp, err = state.Query(req, true)
				c.So(err, ShouldBeNil)
			})
		})
	})
}

func TestWriteRequest(t *testing.T) {
	Convey("Given a leader, a follower and a miner that replays the blocks of the leader", t, func() {
		var (
			kept = keptWrites{}
			open = func(name string) (st *State) {
				fl := path.Join(t.TempDir(), name)
				strg, err := xs.NewSqlite(fmt.Sprint("file:", fl))
				So(err, ShouldBeNil)
				st = NewState(nodeID, strg, nil)
				Reset(func() { So(st.Close(), ShouldBeNil) })
				return
			}
			leader, follower, replica = open("leader"), open("follower"), open("replica")

			write = func(ctx context.Context, qs ...string) error {
				var queries []types.Query
				for _, q := range qs {
					queries = append(queries, buildQuery(q))
				}
				req := buildRequest(types.WriteQuery, queries)
				_, _, err := leader.QueryWithContext(ctx, req, true)
				_, _, ferr := follower.QueryWithContext(ctx, req, false)
				So(ferr == nil, ShouldEqual, err == nil)
				return err
			}
			replicate = func() {
				block := kept.block(leader.Seq())
				So(replica.ReplayBlock(block), ShouldBeNil)
				So(follower.ReplayBlock(block), ShouldBeNil)
			}
			// read runs as another client, which gives up after a while.
			read = func(st *State, q string) (rows []types.ResponseRow) {
				var (
					ref  *QueryTracker
					resp *types.Response
					err  error
					done = make(chan struct{})
				)
				go func() {
					defer close(done)
					ref, resp, err = st.Query(buildRequest(types.ReadQuery, []types.Query{buildQuery(q)}), false)
				}()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("read query timed out")
				}
				So(err, ShouldBeNil)
				ref.UpdateResp(resp)
				return resp.Payload.Rows
			}
			ctx  = context.Background()
			row1 = []types.ResponseRow{{Values: []interface{}{int64(1)}}}
			row3 = append(row1[:1:1], types.ResponseRow{Values: []interface{}{int64(3)}})
		)
		leader.keep = kept.keep
		So(write(ctx, `CREATE TABLE t (a INT UNIQUE)`, `INSERT INTO t VALUES (1)`), ShouldBeNil)

		// unchanged checks that a request had no effect, and that a write after it has one.
		unchanged := func() {
			for _, st := range []*State{leader, follower} {
				So(st.Seq(), ShouldEqual, 2)
				So(read(st, `SELECT a FROM t`), ShouldResemble, row1)
				So(read(st, `SELECT name FROM sqlite_master WHERE type = 'table'`), ShouldHaveLength, 1)
			}
			So(write(ctx, `INSERT INTO t VALUES (3)`), ShouldBeNil)
			replicate()
			for _, st := range []*State{leader, follower, replica} {
				So(st.Seq(), ShouldEqual, 3)
				So(read(st, `SELECT a FROM t`), ShouldResemble, row3)
			}
		}

		failed := func(st *State) (reqs []*types.Request) {
			reqs, _ = st.CommitEx()
			return
		}
		for _, qs := range [][]string{
			{`INSERT INTO t VALUES (2)`, `INSERT INTO t VALUES (1)`},
			{`CREATE TABLE u (a INT UNIQUE ON CONFLICT FAIL)`, `INSERT INTO u VALUES (1), (1)`},
			{`CREATE TABLE u (a INT UNIQUE ON CONFLICT ROLLBACK)`, `INSERT INTO u VALUES (1), (1)`},
			{`CREATE TABLE u (a INT)`, `INSERT INTO t VALUES (1)`},
			{`INSERT INTO t(rowid, a) VALUES (9223372036854775807, 2)`, `INSERT INTO t VALUES (4)`}, // no random rowid
			{`BEGIN`, `INSERT INTO t VALUES (2)`},
			{`INSERT INTO t VALUES (2)`, `COMMIT`},
			{`ROLLBACK`},
			// SQLite would let these change the sequence
			{`PRAGMA user_version = 5`},
			{`PRAGMA application_id = 5`},
		} {
			Convey(fmt.Sprintf("A request that fails should change nothing: %q", qs), func() {
				So(write(ctx, qs...), ShouldNotBeNil)
				So(failed(leader), ShouldHaveLength, 1)
				So(failed(follower), ShouldBeEmpty)
				unchanged()
			})
		}
		Convey("A request without queries should be refused", func() {
			So(write(ctx), ShouldEqual, ErrInvalidRequest)
			unchanged()
		})
		Convey("A canceled request should change nothing", func() {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			So(write(canceled, `INSERT INTO t VALUES (2)`), ShouldWrap, context.Canceled)
			unchanged()
		})
		Convey("A request that is canceled after its execution should be committed", func() {
			canceled, cancel := context.WithCancel(ctx)
			defer cancel()
			leader.keep = func(req *types.Request, resp *types.Response) (func() error, error) {
				cancel()
				return kept.keep(req, resp)
			}
			_, _, err := leader.QueryWithContext(canceled, buildRequest(types.WriteQuery, []types.Query{
				buildQuery(`INSERT INTO t VALUES (3)`),
			}), true)
			So(err, ShouldBeNil)
			So(read(leader, `SELECT a FROM t`), ShouldResemble, row3)
		})
		Convey("A request that is canceled while it runs should change nothing", func() {
			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			So(write(short, `INSERT INTO t VALUES (2)`, `INSERT INTO t VALUES (sleep(200000000))`), ShouldWrap, context.DeadlineExceeded)
			unchanged()
		})
		setHook := func(hook func() int) {
			for _, st := range []*State{leader, follower} {
				conn, err := st.strg.Writer().Conn(ctx)
				So(err, ShouldBeNil)
				So(conn.Raw(func(c interface{}) error {
					c.(*sqlite3.SQLiteConn).RegisterCommitHook(hook)
					return nil
				}), ShouldBeNil)
				So(conn.Close(), ShouldBeNil)
			}
		}
		Convey("A request whose transaction cannot be committed should change nothing", func() {
			setHook(func() int { return 1 })
			So(write(ctx, `INSERT INTO t VALUES (2)`), ShouldNotBeNil)
			setHook(nil)
			So(kept, ShouldNotContainKey, uint64(2))
			So(failed(leader), ShouldBeEmpty)
			unchanged()
		})
		request := func(q string) (req *types.Request) {
			req = buildRequest(types.WriteQuery, []types.Query{buildQuery(q)})
			req.Header.DataHash = hash.THashH([]byte(q)) // each needs its own
			return
		}
		Convey("A follower should execute the writes of the leader in their order", func() {
			var (
				third  = request(`INSERT INTO t SELECT max(a) + 2 FROM t`)
				fourth = request(`INSERT INTO t SELECT max(a) * 2 FROM t`)
				fifth  = request(`INSERT INTO t SELECT max(a) + 1 FROM t`)
				follow = func(req *types.Request, offset uint64) error {
					_, err := follower.WriteAt(req, offset, false)
					return err
				}
				done = func() {
					So(follower.Seq(), ShouldEqual, 5)
					So(follower.early, ShouldBeEmpty)
					So(read(follower, `SELECT a FROM t`), ShouldResemble, []types.ResponseRow{
						row3[0], row3[1], {Values: []interface{}{int64(6)}}, {Values: []interface{}{int64(7)}},
					})
				}
			)
			Convey("If a block brings the one that it lacks", func() {
				So(follow(fourth, 3), ShouldBeNil)
				So(follow(fifth, 4), ShouldBeNil)
				So(read(follower, `SELECT a FROM t`), ShouldResemble, row1)
				early := follower.early
				So(follower.ReplayBlock(blockOf(third, 2)), ShouldBeNil)
				done()
				So(early, ShouldResemble, []earlyWrite{{}, {}}) // not kept in memory
			})
			Convey("If a block brings some that came too early as well", func() {
				So(follow(fourth, 3), ShouldBeNil)
				So(follow(fifth, 4), ShouldBeNil)
				block := blockOf(third, 2)
				block.QueryTxs = append(block.QueryTxs, blockOf(fourth, 3).QueryTxs...)
				So(follower.ReplayBlock(block), ShouldBeNil)
				done()
				So(follow(fourth, 3), ShouldBeNil)
				done()
			})
			Convey("If one fails there at first", func() {
				setHook(func() int { return 1 })
				So(follow(third, 2), ShouldNotBeNil)
				So(follow(fourth, 3), ShouldNotBeNil)
				setHook(nil)
				So(read(follower, `SELECT a FROM t`), ShouldResemble, row1)
				So(follow(fifth, 4), ShouldBeNil)
				done()
			})
			Convey("And keep only some of those that come too early", func() {
				So(follow(fourth, 3), ShouldBeNil)
				for offset := uint64(4); offset <= 3+maxEarly; offset++ {
					if err := follow(fifth, offset); err != nil {
						t.Fatal(err)
					}
				}
				So(follower.early, ShouldHaveLength, maxEarly)
				So(follower.early[0].offset, ShouldEqual, 4) // a block brings those before
			})
			Convey("But the leader should keep all of them", func() {
				for offset := uint64(3); offset <= 3+maxEarly; offset++ {
					if _, err := leader.WriteAt(fifth, offset, false); err != nil {
						t.Fatal(err)
					}
				}
				So(leader.early, ShouldHaveLength, maxEarly+1)
			})
			Convey("And the last one that came for an offset", func() {
				So(follow(fifth, 3), ShouldBeNil)
				So(follow(third, 4), ShouldBeNil)
				So(follow(fourth, 3), ShouldBeNil)
				So(follow(fifth, 4), ShouldBeNil)
				So(follower.ReplayBlock(blockOf(third, 2)), ShouldBeNil)
				done()
			})
			Convey("But not after a block that is refused", func() {
				setHook(func() int { return 1 })
				So(follow(third, 2), ShouldNotBeNil)
				setHook(nil)
				So(follower.ReplayBlock(blockOf(fifth, 4)), ShouldEqual, ErrMissingParent)
				So(follower.Seq(), ShouldEqual, 2)
				So(read(follower, `SELECT a FROM t`), ShouldResemble, row1)
				So(follow(fourth, 3), ShouldBeNil)
				So(follow(fifth, 4), ShouldBeNil)
				done()
			})
		})
		Convey("A write that fails when the leader runs it again should not count as failed", func() {
			at := func(offset uint64, q string) error {
				_, err := leader.WriteAt(request(q), offset, true)
				return err
			}
			limit := func(length int) (old int) {
				conn, err := leader.strg.Writer().Conn(ctx)
				So(err, ShouldBeNil)
				So(conn.Raw(func(c interface{}) error {
					old = c.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_SQL_LENGTH, length)
					return nil
				}), ShouldBeNil)
				So(conn.Close(), ShouldBeNil)
				return
			}
			So(at(3, `INSERT INTO t VALUES (4)`+strings.Repeat(" ", 1000)), ShouldBeNil)
			old := limit(500)
			So(at(2, `INSERT INTO t VALUES (3)`), ShouldBeNil)
			So(leader.RunEarly(), ShouldNotBeNil)
			So(leader.Seq(), ShouldEqual, 3)
			So(leader.End(), ShouldEqual, 4)
			limit(old)
			So(leader.RunEarly(), ShouldBeNil)
			So(leader.Seq(), ShouldEqual, 4)
			So(failed(leader), ShouldBeEmpty)
		})
		Convey("A write that the leader has kept before should stay as it is, also if its commit fails", func() {
			fourth := blockOf(request(`INSERT INTO t VALUES (4)`), 3).QueryTxs[0]
			kept[3] = fourth
			_, err := leader.WriteAt(fourth.Request, 3, false)
			So(err, ShouldBeNil)
			_, err = leader.WriteAt(fourth.Request, 3, true) // Kayak has it too
			So(err, ShouldBeNil)
			So(leader.early, ShouldHaveLength, 1)
			commits := 0
			setHook(func() int { commits++; return commits - 1 }) // only the first one succeeds
			_, err = leader.WriteAt(request(`INSERT INTO t VALUES (3)`), 2, true)
			So(err, ShouldBeNil)
			So(commits, ShouldEqual, 2)
			So(leader.Seq(), ShouldEqual, 3)
			So(kept[3], ShouldPointTo, fourth)
			_, err = leader.WriteAt(fourth.Request, 3, true)
			So(err, ShouldNotBeNil)
			So(commits, ShouldEqual, 3)
			So(kept[3], ShouldPointTo, fourth)
			setHook(nil)
			_, err = leader.WriteAt(fourth.Request, 3, true)
			So(err, ShouldBeNil)
			So(leader.Seq(), ShouldEqual, 4)
			So(leader.early, ShouldBeEmpty)
			So(kept[3], ShouldPointTo, fourth)
		})
		Convey("The leader should not execute a second write at an offset", func() {
			_, err := leader.WriteAt(request(`INSERT INTO t VALUES (3)`), 1, true)
			So(err, ShouldWrap, ErrInvalidOffset)
			unchanged()
		})
		Convey("Reads should finish while tables are created", func() {
			var (
				readErrs = make(chan error, 4)
				stop     = make(chan struct{})
				done     = make(chan error)
			)
			for i := 0; i < cap(readErrs); i++ {
				go func() {
					var err error
					defer func() { readErrs <- err }()
					for err == nil {
						select {
						case <-stop:
							return
						default:
							_, _, err = leader.Query(buildRequest(types.ReadQuery, []types.Query{
								buildQuery(`SELECT a FROM t`),
							}), false)
						}
					}
				}()
			}
			go func() {
				for i := 0; i < 100; i++ {
					_, _, _ = leader.Query(request(fmt.Sprintf(`CREATE TABLE t%d (a INT)`, i)), true)
				}
				close(stop)
				var err error
				for i := 0; i < cap(readErrs); i++ {
					err = errors.Join(err, <-readErrs)
				}
				done <- err
			}()
			select {
			case err := <-done:
				So(err, ShouldBeNil)
			case <-time.After(10 * time.Second):
				t.Fatal("reads and writes timed out")
			}
			So(leader.Seq(), ShouldEqual, 102)
		})
		Convey("A block of another miner should not drop the writes that no block has", func() {
			Convey("If it has no writes", func() {
				So(leader.ReplayBlock(blockOf(buildRequest(types.ReadQuery, []types.Query{
					buildQuery(`SELECT a FROM t`),
				}), 0)), ShouldBeNil)
				unchanged()
			})
			Convey("If it has a write that this miner executed before", func() {
				block := kept.block(leader.Seq())
				So(replica.ReplayBlock(block), ShouldBeNil)
				So(write(ctx, `INSERT INTO t VALUES (3)`), ShouldBeNil)
				So(leader.ReplayBlock(block), ShouldBeNil)
				replicate()
				So(read(replica, `SELECT a FROM t`), ShouldResemble, row3)
			})
			Convey("If it has a newer write", func() {
				So(leader.ReplayBlock(blockOf(request(`INSERT INTO t VALUES (3)`), 2)), ShouldBeNil)
				So(kept.block(leader.Seq()).QueryTxs, ShouldHaveLength, 1)
			})
		})
		Convey("A failed read should not get into a block after that of another miner that has it", func() {
			req := buildRequest(types.ReadQuery, []types.Query{buildQuery(`SELECT a FROM missing`)})
			_, _, err := follower.Query(req, false)
			So(err, ShouldNotBeNil)
			So(follower.ReplayBlock(&types.Block{FailedReqs: []*types.Request{req}}), ShouldBeNil)
			So(failed(follower), ShouldBeEmpty)
		})
		for _, c := range []struct {
			name string
			last *types.Block
		}{
			{"fails", blockOf(request(`INSERT INTO t VALUES (1)`), 3)},
			{"has no parent", blockOf(request(`INSERT INTO t VALUES (4)`), 4)},
			{"is not a write", blockOf(buildRequest(types.QueryType(0xff), nil), 3)},
		} {
			Convey("A block should change nothing if its last request "+c.name, func() {
				block := blockOf(request(`INSERT INTO t VALUES (2)`), 2)
				block.QueryTxs = append(block.QueryTxs, c.last.QueryTxs...)
				So(follower.ReplayBlock(block), ShouldNotBeNil)
				unchanged()
			})
		}
		Convey("A refused block should keep the queries executed before it", func() {
			So(write(ctx, `INSERT INTO t VALUES (3)`), ShouldBeNil)
			block := blockOf(request(`INSERT INTO t VALUES (3)`), 2)
			block.QueryTxs = append(block.QueryTxs, blockOf(request(`INSERT INTO t VALUES (4)`), 3).QueryTxs...)
			refused := &types.Block{QueryTxs: append(block.QueryTxs[:2:2],
				blockOf(request(`INSERT INTO t VALUES (1)`), 4).QueryTxs...)}
			So(follower.ReplayBlock(refused), ShouldNotBeNil)
			So(follower.Seq(), ShouldEqual, 3)
			So(read(follower, `SELECT a FROM t`), ShouldResemble, row3)
			So(follower.ReplayBlock(block), ShouldBeNil)
			So(follower.Seq(), ShouldEqual, 4)
			So(read(follower, `SELECT a FROM t`), ShouldHaveLength, 3)
		})
		for _, module := range []string{"fts3", "fts4"} {
			Convey("A block should have the same effect as its requests on an "+module+" table", func() {
				const seen = `INSERT INTO r SELECT last_insert_rowid(), changes()`
				for _, qs := range [][]string{
					{`CREATE VIRTUAL TABLE f USING ` + module + `(x)`, `CREATE TABLE r (id INT, n INT)`},
					{`INSERT INTO f VALUES ('one')`}, {`INSERT INTO f VALUES ('two')`}, {seen},
					{`INSERT INTO f VALUES ('three'), ('four')`}, {seen},
					{`UPDATE f SET x = 'five' WHERE docid = 1`}, {seen},
					{`DELETE FROM f WHERE docid = 2`}, {seen},
					{`INSERT INTO f VALUES ('six')`}, {`INSERT INTO t VALUES (3)`}, {seen},
					{`INSERT INTO f VALUES ('seven')`, seen, `INSERT INTO f VALUES ('eight')`}, {seen},
					{`INSERT INTO f(f) VALUES ('automerge=2')`},
				} {
					So(write(ctx, qs...), ShouldBeNil)
				}
				for i := 0; i < 20; i++ { // enough for the automatic merge of SQLite, which the driver removes
					var text strings.Builder
					for j := 0; j < 3000; j++ {
						fmt.Fprintf(&text, "w%d ", (i*7919+j*104729)%50021)
					}
					So(write(ctx, `INSERT INTO f VALUES ('`+text.String()+`')`), ShouldBeNil)
				}
				replicate()
				for _, q := range []string{`SELECT * FROM f_segdir`, `SELECT * FROM r`} {
					rows := read(leader, q)
					So(rows, ShouldNotBeEmpty)
					So(read(follower, q), ShouldResemble, rows)
					So(read(replica, q), ShouldResemble, rows)
				}
			})
		}
		Convey("A request should not see last_insert_rowid() and changes() of an earlier one", func() {
			const seen = `INSERT INTO r SELECT last_insert_rowid(), changes()`
			So(write(ctx, `CREATE TABLE r (id INT, n INT)`), ShouldBeNil)
			So(write(ctx, `INSERT INTO t VALUES (3)`), ShouldBeNil)
			So(write(ctx, seen), ShouldBeNil)
			So(write(ctx, `INSERT INTO t VALUES (4)`, seen), ShouldBeNil)
			So(write(ctx, `INSERT INTO t VALUES (5)`, `INSERT INTO t VALUES (4)`), ShouldNotBeNil) // replica does not run it
			So(write(ctx, seen), ShouldBeNil)
			_, resp, err := leader.Query(request(`CREATE TABLE u (a INT)`), true)
			So(err, ShouldBeNil)
			So(resp.Header.LastInsertID, ShouldEqual, 0)
			So(resp.Header.AffectedRows, ShouldEqual, 0)
			replicate()
			for _, st := range []*State{leader, follower, replica} {
				So(read(st, `SELECT * FROM r`), ShouldResemble, []types.ResponseRow{
					{Values: []interface{}{int64(0), int64(0)}},
					{Values: []interface{}{int64(3), int64(1)}},
					{Values: []interface{}{int64(0), int64(0)}},
				})
			}
		})
		Convey("An fts5 table should be the same after failed requests, restarts and a replay", func() {
			// restart gives a miner a new connection.
			restart := func(st *State) {
				conn, err := st.strg.Writer().Conn(ctx)
				So(err, ShouldBeNil)
				So(conn.Raw(func(interface{}) error { return driver.ErrBadConn }), ShouldEqual, driver.ErrBadConn)
			}
			const seen = `INSERT INTO r SELECT f, rank FROM f WHERE f MATCH 'one OR two' ORDER BY rank`
			for _, qs := range [][]string{
				{`CREATE VIRTUAL TABLE f USING fts5(x)`, `CREATE TABLE r (id, n)`},
				{`INSERT INTO f VALUES ('one two three')`}, {`INSERT INTO f VALUES ('two'), ('four')`}, {seen},
				{`INSERT INTO f(f, rank) VALUES ('automerge', 2)`}, {seen},
				{`UPDATE f SET x = 'one' WHERE rowid = 2`}, {seen},
				{`DELETE FROM f WHERE rowid = 1`}, {seen},
				{`INSERT INTO f(f) VALUES ('rebuild')`}, {`INSERT INTO f VALUES ('two one')`}, {seen},
				{`INSERT INTO f(f, rank) VALUES ('rank', 'bm25(3.0)')`}, {seen, `INSERT INTO f VALUES ('one')`, seen},
			} {
				So(write(ctx, qs...), ShouldBeNil)
				restart(follower)
				for _, c := range []struct {
					queries []string
					refusal string
				}{
					{[]string{`INSERT INTO f(f, rank) VALUES ('secure-delete', 1)`, `INSERT INTO t VALUES (1)`},
						"execute at #1 failed: UNIQUE constraint failed: t.a"},
					{[]string{`INSERT INTO f(f, rank) VALUES ('rank', 'bm25(2.0)')`, `INSERT INTO t VALUES (1)`},
						"execute at #1 failed: UNIQUE constraint failed: t.a"},
					{[]string{`REPLACE INTO f_config VALUES ('rank', 'bm25(2.0)')`},
						"execute at #0 failed: table f_config may not be modified"},
				} {
					err := write(ctx, c.queries...)
					So(err, ShouldNotBeNil)
					So(err.Error(), ShouldEqual, c.refusal)
				}
			}
			replicate()
			for _, table := range []string{"f_data", "f_idx", "f_content", "f_docsize", "f_config", "r"} {
				rows := read(leader, `SELECT * FROM `+table)
				So(rows, ShouldNotBeEmpty)
				So(read(follower, `SELECT * FROM `+table), ShouldResemble, rows)
				So(read(replica, `SELECT * FROM `+table), ShouldResemble, rows)
			}
		})
		Convey("A block should have the same effect as its requests on a copy of the schema", func() {
			const long = `printf('%.*c', 5000, 'x')`
			for _, qs := range [][]string{
				{`CREATE VIRTUAL TABLE f USING fts4(x)`, `CREATE VIRTUAL TABLE g USING fts4(x)`},
				{`INSERT INTO g VALUES (` + long + `)`, `INSERT INTO f VALUES (` + long + `)`},
				{`DROP TABLE f`, `CREATE VIRTUAL TABLE h USING fts4(x)`,
					`CREATE TABLE r (type TEXT, name TEXT, tbl_name TEXT, rootpage INT, sql TEXT)`},
				{`INSERT INTO r SELECT * FROM sqlite_master`},
			} {
				So(write(ctx, qs...), ShouldBeNil)
			}
			replicate()
			rows := read(leader, `SELECT * FROM r`)
			So(rows, ShouldNotBeEmpty)
			So(read(follower, `SELECT * FROM r`), ShouldResemble, rows)
			So(read(replica, `SELECT * FROM r`), ShouldResemble, rows)
		})
		Convey("A request should see its own changes", func() {
			So(write(ctx, `INSERT INTO t VALUES (3)`, `DELETE FROM t WHERE a = 1`,
				`INSERT INTO t SELECT a + 1 FROM t`), ShouldBeNil)
			replicate()
			for _, st := range []*State{leader, follower, replica} {
				So(st.Seq(), ShouldEqual, 5)
				So(read(st, `SELECT sum(a) FROM t`), ShouldResemble,
					[]types.ResponseRow{{Values: []interface{}{int64(7)}}})
			}
		})
	})
}

func TestRestart(t *testing.T) {
	for _, how := range []string{"stopped", "killed"} {
		Convey("Given miners that were "+how+" after a write that no block has", t, func() {
			type miner struct {
				*State
				file string
				kept keptWrites
			}
			var (
				open = func(m *miner) *miner {
					strg, err := xs.NewSqlite(fmt.Sprint("file:", m.file))
					So(err, ShouldBeNil)
					m.State = NewState(nodeID, strg, m.kept.keep)
					Reset(func() { So(m.Close(), ShouldBeNil) })
					return m
				}
				restart = func(ms ...**miner) {
					for _, m := range ms {
						next := &miner{file: (*m).file, kept: (*m).kept}
						if how == "stopped" {
							So((*m).Close(), ShouldBeNil)
						} else { // a killed miner leaves its files as they are now
							next.file += "-killed"
							for _, suffix := range []string{"", "-wal"} {
								data, err := os.ReadFile((*m).file + suffix)
								So(err, ShouldBeNil)
								So(os.WriteFile(next.file+suffix, data, 0600), ShouldBeNil)
							}
						}
						*m = open(next)
					}
				}
				dir    = t.TempDir()
				create = func(name string) *miner {
					return open(&miner{file: path.Join(dir, name), kept: keptWrites{}})
				}
				leader, follower, other, mirror = create("leader"), create("follower"), create("other"), create("mirror")

				// write is a write that reaches first from a client, and the others at once from first
				write = func(q string, first *miner, others ...*miner) {
					req := buildRequest(types.WriteQuery, []types.Query{buildQuery(q)})
					_, _, err := first.Query(req, true)
					So(err, ShouldBeNil)
					for _, m := range others {
						_, _, err = m.Query(req, false)
						So(err, ShouldBeNil)
					}
				}
				// replicate sends a block of the producer to the others, twice: a miner that stops before it
				// has stored the block gets it again
				replicate = func(producer *miner, others ...**miner) {
					block := producer.kept.block(producer.Seq())
					for _, m := range others {
						So((*m).ReplayBlock(block), ShouldBeNil)
						restart(m)
						So((*m).ReplayBlock(block), ShouldBeNil)
					}
				}
				rows = func(st *miner) (rows []int64) {
					_, resp, err := st.Query(buildRequest(types.ReadQuery, []types.Query{
						buildQuery(`SELECT a FROM t ORDER BY rowid`),
					}), false)
					So(err, ShouldBeNil)
					for _, r := range resp.Payload.Rows {
						rows = append(rows, r.Values[0].(int64))
					}
					return
				}
			)
			Convey("Strong consistency: all should execute each write once", func() {
				write(`CREATE TABLE t (a INT)`, leader, follower, other)
				write(`INSERT INTO t VALUES (1)`, leader, follower, other)
				replicate(leader, &follower, &other, &mirror)
				write(`INSERT INTO t VALUES (2)`, leader, follower, other)
				restart(&leader, &follower, &mirror)
				write(`INSERT INTO t VALUES (3)`, leader, follower, other)
				replicate(leader, &follower, &other, &mirror)
				for _, m := range []*miner{leader, follower, other, mirror} {
					So(rows(m), ShouldResemble, []int64{1, 2, 3})
				}
			})
			Convey("Eventual consistency: all should execute the writes of the leader from its blocks", func() {
				write(`CREATE TABLE t (a INT)`, leader)
				write(`INSERT INTO t VALUES (1)`, leader)
				replicate(leader, &follower, &other, &mirror)
				write(`INSERT INTO t VALUES (2)`, leader)
				restart(&leader)
				write(`INSERT INTO t VALUES (3)`, leader)
				replicate(leader, &follower, &other, &mirror)
				for _, m := range []*miner{leader, follower, other, mirror} {
					So(rows(m), ShouldResemble, []int64{1, 2, 3})
				}
			})
		})
	}
}

func TestSameOnEveryMiner(t *testing.T) {
	for _, c := range []struct {
		name     string
		requests [][]string
		refused  map[int]string
	}{
		{"a full-text table is dropped after its first merge command and a change of another table", [][]string{
			{`CREATE TABLE t (a INT)`}, {`CREATE VIRTUAL TABLE f USING fts3(x)`}, {`INSERT INTO f VALUES ('a')`},
			{`INSERT INTO f(f) VALUES ('merge=8,2')`}, {`ALTER TABLE t ADD COLUMN b INT`}, {`DROP TABLE f`},
			{`CREATE VIRTUAL TABLE f USING fts3(x)`}, {`INSERT INTO f VALUES ('b')`},
		}, map[int]string{}},
		{"a full-text table uses the columns of a table that a later request replaces", [][]string{
			{`CREATE TABLE t (a TEXT)`}, {`CREATE VIRTUAL TABLE f USING fts4(content=t)`},
			{`INSERT INTO f(docid, a) VALUES (1, 'x')`, `DROP TABLE t`, `CREATE TABLE t (b TEXT)`},
			{`INSERT INTO t VALUES ('x'), ('y')`}, {`INSERT INTO f(docid, b) VALUES (2, 'y')`},
		}, map[int]string{}},
		{"a request drops a table before the full-text table that uses its columns", [][]string{
			{`CREATE TABLE t (a TEXT)`}, {`CREATE VIRTUAL TABLE f USING fts4(content=t)`},
			{`INSERT INTO t VALUES ('x')`}, {`INSERT INTO f(docid, a) VALUES (1, 'x')`},
			{`DROP TABLE t`, `DROP TABLE f`},
			{`INSERT INTO t VALUES ('y')`, `INSERT INTO f(docid, a) VALUES (2, 'y')`},
		}, map[int]string{4: "execute at #1 failed: no such table: main.t"}},
	} {
		Convey("A leader, a miner that starts again before each request and one that only gets a block should "+
			"have the same results and rows when "+c.name, t, func() {
			var (
				dir  = t.TempDir()
				kept = keptWrites{}
				open = func(name string) *State {
					strg, err := xs.NewSqlite("file:" + path.Join(dir, name))
					So(err, ShouldBeNil)
					return NewState(nodeID, strg, kept.keep)
				}
				leader, replica = open("leader"), open("replica")
				refused         = map[int]string{}
			)
			for i, qs := range c.requests {
				var queries []types.Query
				for _, q := range qs {
					queries = append(queries, buildQuery(q))
				}
				req := buildRequest(types.WriteQuery, queries)
				_, want, err := leader.Query(req, true)
				restarted := open("restarted")
				_, got, rerr := restarted.Query(req, false)
				So(restarted.Close(), ShouldBeNil)
				if err != nil {
					So(rerr, ShouldBeError, err.Error())
					refused[i] = err.Error()
					continue
				}
				So(rerr, ShouldBeNil)
				So(got.Header.AffectedRows, ShouldEqual, want.Header.AffectedRows)
				So(got.Header.LastInsertID, ShouldEqual, want.Header.LastInsertID)
			}
			So(refused, ShouldResemble, c.refused)
			So(replica.ReplayBlock(kept.block(leader.Seq())), ShouldBeNil)
			So(leader.Close(), ShouldBeNil)
			So(replica.Close(), ShouldBeNil)

			// content returns the rows of sqlite_master, which has the root pages, and of all tables that have
			// pages, also of those behind a full-text table. The files themselves can differ in unused bytes:
			// which of them a page keeps when SQLite uses it again depends on the transaction that has freed it.
			content := func(name string) map[string][][]interface{} {
				db, err := sql.Open("sqlite3", path.Join(dir, name))
				So(err, ShouldBeNil)
				defer func() { _ = db.Close() }()
				content := make(map[string][][]interface{})
				read := func(q string) [][]interface{} {
					rows, err := db.Query(q)
					So(err, ShouldBeNil)
					defer func() { _ = rows.Close() }()
					cols, err := rows.Columns()
					So(err, ShouldBeNil)
					for rows.Next() {
						row, dest := make([]interface{}, len(cols)), make([]interface{}, len(cols))
						for i := range row {
							dest[i] = &row[i]
						}
						So(rows.Scan(dest...), ShouldBeNil)
						content[q] = append(content[q], row)
					}
					So(rows.Err(), ShouldBeNil)
					return content[q]
				}
				So(read(`PRAGMA integrity_check`), ShouldResemble, [][]interface{}{{"ok"}})
				So(read(`SELECT * FROM sqlite_master`), ShouldNotBeEmpty)
				for _, table := range read(`SELECT name FROM sqlite_master WHERE type = 'table' AND rootpage > 0`) {
					read(fmt.Sprintf(`SELECT rowid, * FROM "%s"`, table[0]))
				}
				return content
			}
			So(content("restarted"), ShouldResemble, content("leader"))
			So(content("replica"), ShouldResemble, content("leader"))
		})
	}
}
