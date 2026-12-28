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

package worker

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/kayak"
	kt "github.com/CovenantSQL/CovenantSQL/kayak/types"
	kl "github.com/CovenantSQL/CovenantSQL/kayak/wal"
	"github.com/CovenantSQL/CovenantSQL/proto"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/sqlchain"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
	x "github.com/CovenantSQL/CovenantSQL/xenomint"
	xs "github.com/CovenantSQL/CovenantSQL/xenomint/sqlite"
)

var rootHash = hash.Hash{}

const PubKeyStorePath = "./public.keystore"

// testDatabaseID is the database of the running test. Each run of a test gets another one, because all
// chains share a LevelDB that may outlive the run.
var testDatabaseID proto.DatabaseID

// cancelCommitHandler cancels the caller only after kayak has dequeued the commit.
type cancelCommitHandler struct {
	*Database
	cancel         context.CancelFunc
	callerReturned <-chan struct{}
	committed      chan error
}

func (h *cancelCommitHandler) Commit(req interface{}, offset uint64, isLeader bool) (interface{}, error) {
	h.cancel()
	// Keep the result unavailable until Query has returned on cancellation.
	<-h.callerReturned
	result, err := h.Database.Commit(req, offset, isLeader)
	h.committed <- err
	return result, err
}

func TestSingleDatabase(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	// init as single node database
	Convey("test database", t, func() {
		var err error
		var server *rpc.Server
		var cleanup func()
		cleanup, server, err = initNode()
		So(err, ShouldBeNil)

		var rootDir string
		rootDir, err = os.MkdirTemp("", "db_test_")
		So(err, ShouldBeNil)

		// create mux service
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)

		chainMuxService, err := sqlchain.NewMuxService("sqlchain", server)
		So(err, ShouldBeNil)

		// create peers
		var peers *proto.Peers
		peers, err = getPeers(1)
		So(err, ShouldBeNil)

		// create file
		cfg := &DBConfig{
			DatabaseID:       testDatabaseID,
			DataDir:          rootDir,
			KayakMux:         kayakMuxService,
			ChainMux:         chainMuxService,
			MaxWriteTimeGap:  time.Second * 5,
			UpdateBlockCount: 2,
		}

		// create genesis block
		var block *types.Block
		block, err = types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)

		// create database
		var db *Database
		db, err = NewDatabase(cfg, peers, block)
		So(err, ShouldBeNil)

		Convey("test query rewrite", func() {
			// test query rewrite
			var writeQuery *types.Request
			var res *types.Response
			writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
				"create table test (col1 int, col2 string)",
				"create index test_index on test (col1)",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(writeQuery)
			So(err, ShouldBeNil)

			// test show tables query
			var readQuery *types.Request
			readQuery, err = buildQuery(types.ReadQuery, 1, 2, []string{
				"show tables",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values[0], ShouldResemble, "test")

			// test show full tables query
			readQuery, err = buildQuery(types.ReadQuery, 1, 3, []string{
				"show full tables",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values[0], ShouldResemble, "test")

			// test show create table
			readQuery, err = buildQuery(types.ReadQuery, 1, 4, []string{
				"show create table test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			byteStr, isStr := res.Payload.Rows[0].Values[0].(string)
			So(isStr, ShouldBeTrue)
			So(strings.ToUpper(string(byteStr)), ShouldContainSubstring, "CREATE")

			// test show table
			readQuery, err = buildQuery(types.ReadQuery, 1, 5, []string{
				"show table test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(2))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldHaveLength, 6)
			So(res.Payload.Rows[0].Values[1], ShouldResemble, "col1")
			So(res.Payload.Rows[1].Values, ShouldHaveLength, 6)
			So(res.Payload.Rows[1].Values[1], ShouldResemble, "col2")

			// test desc table
			readQuery, err = buildQuery(types.ReadQuery, 1, 6, []string{
				"desc test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(2))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldHaveLength, 6)
			So(res.Payload.Rows[0].Values[1], ShouldResemble, "col1")
			So(res.Payload.Rows[1].Values, ShouldHaveLength, 6)
			So(res.Payload.Rows[1].Values[1], ShouldResemble, "col2")

			// test show index from table
			readQuery, err = buildQuery(types.ReadQuery, 1, 7, []string{
				"show index from table test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values[0], ShouldResemble, "test_index")
		})

		Convey("test read write", func() {
			// test write query
			var writeQuery *types.Request
			var res *types.Response
			writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
				"create table test (test int)",
				"insert into test values(1)",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(writeQuery)
			So(err, ShouldBeNil)
			So(res.Header.RowCount, ShouldEqual, 0)

			// test select query
			var readQuery *types.Request
			readQuery, err = buildQuery(types.ReadQuery, 1, 2, []string{
				"select * from test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Columns, ShouldResemble, []string{"test"})
			So(res.Payload.DeclTypes, ShouldResemble, []string{"INT"})
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values[0], ShouldEqual, 1)

			err = db.Shutdown()
			So(err, ShouldBeNil)
		})

		Convey("test invalid request", func() {
			var writeQuery *types.Request
			var res *types.Response
			writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
				"create table test (test int)",
				"insert into test values(1)",
			})
			So(err, ShouldBeNil)

			// request once
			res, err = db.Query(writeQuery)
			So(err, ShouldBeNil)
			So(res.Header.RowCount, ShouldEqual, 0)

			// request again with same sequence
			writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
				"insert into test values(2)",
			})
			res, err = db.Query(writeQuery)
			So(err, ShouldNotBeNil)

			// request again with low sequence
			writeQuery, err = buildQuery(types.WriteQuery, 1, 0, []string{
				"insert into test values(3)",
			})
			res, err = db.Query(writeQuery)
			So(err, ShouldNotBeNil)

			// request with invalid timestamp
			writeQuery, err = buildQueryWithTimeShift(types.WriteQuery, 1, 2, time.Second*100, []string{
				"insert into test values(4)",
			})
			res, err = db.Query(writeQuery)
			So(err, ShouldNotBeNil)

			// request with invalid timestamp
			writeQuery, err = buildQueryWithTimeShift(types.WriteQuery, 1, 2, -time.Second*100, []string{
				"insert into test values(5)",
			})
			res, err = db.Query(writeQuery)
			So(err, ShouldNotBeNil)

			// request with different connection id
			writeQuery, err = buildQuery(types.WriteQuery, 2, 1, []string{
				"insert into test values(6)",
			})
			res, err = db.Query(writeQuery)
			So(err, ShouldBeNil)

			// read query, test records
			var readQuery *types.Request
			readQuery, err = buildQuery(types.ReadQuery, 1, 2, []string{
				"select * from test",
			})
			So(err, ShouldBeNil)

			res, err = db.Query(readQuery)

			So(res.Header.RowCount, ShouldEqual, uint64(2))
			So(res.Payload.Columns, ShouldResemble, []string{"test"})
			So(res.Payload.DeclTypes, ShouldResemble, []string{"INT"})
			So(res.Payload.Rows, ShouldNotBeEmpty)
			So(len(res.Payload.Rows), ShouldEqual, 2)
			So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
			So(res.Payload.Rows[0].Values[0], ShouldEqual, 1)
			So(res.Payload.Rows[1].Values[0], ShouldEqual, 6)

			err = db.Shutdown()
			So(err, ShouldBeNil)
		})

		Convey("refused response", func() {
			// The read is executed and pooled for the next block, then the ack index refuses
			// its response: its request time is older than the query TTL allows. The leaves use
			// one database ID and one block store, so the chain can start with blocks of the
			// earlier leaves.
			readQuery, err := buildQueryWithTimeShift(types.ReadQuery, 1, 1, 2*time.Minute, []string{
				"select 1",
			})
			So(err, ShouldBeNil)
			_, before, _, err := db.chain.FetchBlockByCount(-1)
			So(err, ShouldBeNil)
			_, err = db.Query(readQuery)
			So(err, ShouldWrap, sqlchain.ErrQueryExpired)

			// The next block is still produced, with the read
			var block *types.Block
			count := before
			for i := 0; i < 50 && count == before; i++ {
				time.Sleep(conf.GConf.SQLChainPeriod / 10)
				block, count, _, err = db.chain.FetchBlockByCount(-1)
				So(err, ShouldBeNil)
			}
			So(count, ShouldBeGreaterThan, before)
			So(block.QueryTxs, ShouldHaveLength, 1)
			So(block.QueryTxs[0].Request.Header.Hash(), ShouldEqual, readQuery.Header.Hash())
		})

		Convey("committed write after caller cancellation", func() {
			writeQuery, err := buildQuery(types.WriteQuery, 1, 1, []string{
				"create table canceled_write (value int)",
				"insert into canceled_write values (1)",
			})
			So(err, ShouldBeNil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			writeQuery.SetContext(ctx)
			callerReturned := make(chan struct{})
			committed := make(chan error, 1)

			// Use the existing storage callback to cancel after enqueueing, with no
			// result ready for commitFuture.Get to choose instead of cancellation.
			// Rebuilding the runtime on the same WAL relies on this leaf starting with an empty WAL.
			So(db.kayakRuntime.Shutdown(), ShouldBeNil)
			runtimeCfg := *db.kayakConfig
			runtimeCfg.Handler = &cancelCommitHandler{db, cancel, callerReturned, committed}
			db.kayakRuntime, err = kayak.NewRuntime(&runtimeCfg)
			So(err, ShouldBeNil)
			db.mux.register(db.dbID, db.kayakRuntime)
			So(db.kayakRuntime.Start(), ShouldBeNil)

			_, before, _, err := db.chain.FetchBlockByCount(-1)
			So(err, ShouldBeNil)
			_, err = db.Query(writeQuery)
			close(callerReturned)
			So(err, ShouldWrap, context.Canceled)
			select {
			case err = <-committed:
				So(err, ShouldBeNil)
			case <-time.After(5 * time.Second):
				t.Fatal("commit did not finish after the caller returned")
			}

			var block *types.Block
			count := before
			for i := 0; i < 50 && count == before; i++ {
				time.Sleep(conf.GConf.SQLChainPeriod / 10)
				block, count, _, err = db.chain.FetchBlockByCount(-1)
				So(err, ShouldBeNil)
			}
			So(count, ShouldBeGreaterThan, before)
			So(block.Verify(), ShouldBeNil)
			So(block.QueryTxs, ShouldHaveLength, 1)
			tx := block.QueryTxs[0]
			So(tx.Request.Header.Hash(), ShouldResemble, writeQuery.Header.Hash())
			So(tx.Response.RequestHash, ShouldResemble, writeQuery.Header.Hash())
			So(tx.Response.AffectedRows, ShouldEqual, 1)
			key, err := kms.GetLocalPrivateKey()
			So(err, ShouldBeNil)
			addr, err := crypto.PubKeyHash(key.PubKey())
			So(err, ShouldBeNil)
			So(tx.Response.ResponseAccount, ShouldResemble, addr)
			So(tx.Response.VerifyHash(), ShouldBeNil)
		})

		Convey("corner case", func() {
			var req *types.Request
			var err error
			req, err = buildQuery(-1, 1, 1, []string{
				"create table test (test int)",
			})
			So(err, ShouldBeNil)
			_, err = db.Query(req)
			So(err, ShouldNotBeNil)

			var writeQuery *types.Request
			var res *types.Response
			writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
				"create table test (test int)",
			})
			So(err, ShouldBeNil)
			res, err = db.Query(writeQuery)
			So(err, ShouldBeNil)

			// read query, test records
			var readQuery *types.Request
			readQuery, err = buildQuery(types.ReadQuery, 1, 2, []string{
				"select * from test",
			})
			So(err, ShouldBeNil)
			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			So(res.Header.RowCount, ShouldEqual, uint64(0))
			So(res.Payload.Columns, ShouldResemble, []string{"test"})
			So(res.Payload.DeclTypes, ShouldResemble, []string{"INT"})
			So(res.Payload.Rows, ShouldBeEmpty)

			// write query, test failed
			writeQuery, err = buildQuery(types.WriteQuery, 1, 3, []string{
				"insert into test2 values(1)", // table should not exists
			})
			So(err, ShouldBeNil)
			res, err = db.Query(writeQuery)
			So(err, ShouldNotBeNil)

			// read query, test dynamic fields
			readQuery, err = buildQuery(types.ReadQuery, 1, 4, []string{
				"select 1 as test",
			})
			So(err, ShouldBeNil)
			res, err = db.Query(readQuery)
			So(err, ShouldBeNil)

			// wait for callback to sign signature
			time.Sleep(time.Millisecond * 10)

			So(res.Header.RowCount, ShouldEqual, uint64(1))
			So(res.Payload.Columns, ShouldResemble, []string{"test"})
			So(res.Payload.DeclTypes, ShouldResemble, []string{""})
			So(res.Payload.Rows, ShouldNotBeEmpty)

			// test ack
			var ack *types.Ack
			ack, err = buildAck(res)
			So(err, ShouldBeNil)

			err = db.Ack(ack)
			So(err, ShouldBeNil)

			// test update peers
			peers, err = getPeers(2)
			So(err, ShouldBeNil)
			err = db.UpdatePeers(peers)
			So(err, ShouldBeNil)
		})

		Reset(func() {
			db.Shutdown()
			os.RemoveAll(rootDir)
			cleanup()
		})
	})
}

// fetchedLogs is a leader that sends its logs only when they are fetched.
type fetchedLogs map[uint64]*kt.Log

func (l fetchedLogs) Call(_ string, req interface{}, resp interface{}) error {
	resp.(*kt.FetchResponse).Log = l[req.(*kt.FetchRequest).Index]
	return nil
}

func TestCommitFetchedLogs(t *testing.T) {
	Convey("Given a follower that missed the prepare logs of some writes", t, func() {
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		// the chain does not look for blocks at its peer, which does not run
		conf.GConf.SQLChainPeriod = time.Hour
		rootDir, err := os.MkdirTemp("", "db_test_")
		So(err, ShouldBeNil)
		defer os.RemoveAll(rootDir)
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)
		chainMuxService, err := sqlchain.NewMuxService("sqlchain", server)
		So(err, ShouldBeNil)

		peers, err := getPeers(1)
		So(err, ShouldBeNil)
		leader := proto.NodeID("0000000000000000000000000000000000000000000000000000000000000001")
		peers.Leader = leader
		peers.Servers = append(peers.Servers, leader)
		privateKey, _, err := getKeys()
		So(err, ShouldBeNil)
		So(peers.Sign(privateKey), ShouldBeNil)

		cfg := &DBConfig{
			DatabaseID:       testDatabaseID,
			RootDir:          rootDir,
			DataDir:          rootDir,
			KayakMux:         kayakMuxService,
			ChainMux:         chainMuxService,
			MaxWriteTimeGap:  5 * time.Second,
			UpdateBlockCount: 2,
		}
		genesis, err := types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)
		db, err := NewDatabase(cfg, peers, genesis)
		So(err, ShouldBeNil)
		defer func() { _ = db.Shutdown() }()

		missed := fetchedLogs{}
		db.kayakRuntime.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller { return missed }

		var index, offset uint64 // of the next log and the next write
		request := func(qt types.QueryType, id proto.DatabaseID, age time.Duration, query string) *types.Request {
			req, err := buildQueryEx(qt, 1, index+1, age, id, []string{query})
			So(err, ShouldBeNil)
			return req
		}
		// logs returns the prepare log and the commit log of the next write
		logs := func(req *types.Request) (prepare, commit *kt.Log) {
			data, err := db.EncodePayload(req)
			So(err, ShouldBeNil)
			prepare = &kt.Log{LogHeader: kt.LogHeader{Index: index, Type: kt.LogPrepare, Producer: leader}, Data: data}
			data = binary.BigEndian.AppendUint64(nil, index)
			data = binary.BigEndian.AppendUint64(data, max(index, 1)-1) // the commit log before
			data = binary.BigEndian.AppendUint64(data, offset)
			commit = &kt.Log{LogHeader: kt.LogHeader{Index: index + 1, Type: kt.LogCommit, Producer: leader}, Data: data}
			index += 2
			return
		}
		apply := func(req *types.Request) {
			prepare, commit := logs(req)
			So(db.kayakRuntime.FollowerApply(leader, prepare), ShouldBeNil)
			So(db.kayakRuntime.FollowerApply(leader, commit), ShouldBeNil)
			offset++
		}
		push := func(query string) {
			apply(request(types.WriteQuery, cfg.DatabaseID, 0, query))
		}
		restart := func() {
			So(db.Shutdown(), ShouldBeNil)
			db, err = NewDatabase(cfg, peers, genesis)
			So(err, ShouldBeNil)
		}
		rows := func() (values []interface{}) {
			resp, err := db.chain.Query(request(types.ReadQuery, cfg.DatabaseID, 0, "SELECT v FROM t"), false)
			So(err, ShouldBeNil)
			for _, row := range resp.Payload.Rows {
				values = append(values, row.Values...)
			}
			return
		}

		Convey("It should execute the writes that are signed for its database, and only those", func() {
			push("CREATE TABLE t (v INT)")

			unsigned := request(types.WriteQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (1)")
			unsigned.Header.Signature = nil
			otherDatabase := request(types.WriteQuery, proto.DatabaseID(rootHash.String()), 0, "INSERT INTO t VALUES (2)")
			notAWrite := request(types.ReadQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (2)")
			expired := request(types.WriteQuery, cfg.DatabaseID, 2*cfg.MaxWriteTimeGap, "INSERT INTO t VALUES (3)")
			// the follower waits LogWaitTimeout before it fetches a log, here for all of them at once
			var commits []*kt.Log
			for _, req := range []*types.Request{unsigned, otherDatabase, notAWrite, expired} {
				prepare, commit := logs(req)
				missed[prepare.Index] = prepare
				commits = append(commits, commit)
			}
			errs := make(chan error)
			for _, commit := range commits {
				go func() { errs <- db.kayakRuntime.FollowerApply(leader, commit) }()
			}
			for range commits {
				So(<-errs, ShouldBeNil)
			}
			offset++ // the leader has refused the others as well
			So(rows(), ShouldResemble, []interface{}{int64(3)})

			push("INSERT INTO t VALUES (4)")
			restart()
			push("INSERT INTO t VALUES (5)")
			So(rows(), ShouldResemble, []interface{}{int64(3), int64(4), int64(5)})
		})
		Convey("It should execute each write once, wherever it gets it from", func() {
			push("CREATE TABLE t (v INT)")
			// It stops between the log and the database
			prepare, commit := logs(request(types.WriteQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (1)"))
			offset++
			So(db.kayakWal.Write(prepare), ShouldBeNil)
			So(db.kayakWal.Write(commit), ShouldBeNil)
			restart()
			So(rows(), ShouldResemble, []interface{}{int64(1)})
			// A block brings a write before its logs
			req := request(types.WriteQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (2)")
			_, err := db.chain.WriteAt(req, offset, false)
			So(err, ShouldBeNil)
			apply(req)
			push("INSERT INTO t VALUES (3)")
			restart()
			So(rows(), ShouldResemble, []interface{}{int64(1), int64(2), int64(3)})
		})
		Convey("It should not execute a write before the one that it lacks", func() {
			push("CREATE TABLE t (v INT)")
			// The leader has executed the first one, but a kill has kept it from the log
			first := request(types.WriteQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (1)")
			second := request(types.WriteQuery, cfg.DatabaseID, 0, "INSERT INTO t VALUES (2)")
			offset++
			apply(second)
			So(rows(), ShouldBeEmpty)
			restart()
			So(rows(), ShouldBeEmpty)
			for i, req := range []*types.Request{first, second} { // the next block brings both
				_, err := db.chain.WriteAt(req, uint64(i+1), false)
				So(err, ShouldBeNil)
			}
			push("INSERT INTO t VALUES (3)")
			So(rows(), ShouldResemble, []interface{}{int64(1), int64(2), int64(3)})
		})
	})
}

// newDBConfig returns the config of a new database and its genesis block.
func newDBConfig(t *testing.T, server *rpc.Server) (cfg *DBConfig, genesis *types.Block) {
	rootDir := t.TempDir()
	kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
	So(err, ShouldBeNil)
	chainMuxService, err := sqlchain.NewMuxService("sqlchain", server)
	So(err, ShouldBeNil)
	cfg = &DBConfig{
		DatabaseID:       testDatabaseID,
		RootDir:          rootDir,
		DataDir:          rootDir,
		KayakMux:         kayakMuxService,
		ChainMux:         chainMuxService,
		MaxWriteTimeGap:  5 * time.Second,
		UpdateBlockCount: 2,
	}
	genesis, err = types.CreateRandomBlock(rootHash, true)
	So(err, ShouldBeNil)
	return
}

// peerCaller calls the Kayak runtime of another node in the name of node self.
type peerCaller struct {
	self proto.NodeID
	peer *kayak.Runtime
}

func (c peerCaller) Call(_ string, req interface{}, resp interface{}) (err error) {
	switch r := req.(type) {
	case *kt.ApplyRequest:
		err = c.peer.FollowerApply(c.self, r.Log)
	case *kt.FetchRequest:
		resp.(*kt.FetchResponse).Log, err = c.peer.Fetch(context.Background(), c.self, r.Index)
	}
	return
}

// kayakFollower is a follower without a chain, so it gets writes only from Kayak.
type kayakFollower struct {
	Database // for the payloads
	st       *x.State
}

func (f *kayakFollower) Check(interface{}) error {
	return nil
}

func (f *kayakFollower) Seq() uint64 {
	return f.st.Seq()
}

func (f *kayakFollower) Commit(req interface{}, offset uint64, isLeader bool) (interface{}, error) {
	return f.st.WriteAt(req.(*types.Request), offset, isLeader)
}

func TestMissingCommitLogs(t *testing.T) {
	Convey("Given a leader and a follower", t, func() {
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		conf.GConf.SQLChainPeriod = time.Hour // no block
		cfg, genesis := newDBConfig(t, server)
		peers, err := getPeers(1)
		So(err, ShouldBeNil)
		leaderID, followerID := peers.Leader, proto.NodeID("0000000000000000000000000000000000000000000000000000000000000001")
		peers.Servers = append(peers.Servers, followerID)
		privateKey, _, err := getKeys()
		So(err, ShouldBeNil)
		So(peers.Sign(privateKey), ShouldBeNil)

		var db *Database
		strg, err := xs.NewSqlite(filepath.Join(t.TempDir(), StorageFileName))
		So(err, ShouldBeNil)
		st := x.NewState(followerID, strg, nil)
		defer func() { _ = st.Close() }()
		follower, err := kayak.NewRuntime(&kt.RuntimeConfig{
			Handler:        &kayakFollower{st: st},
			LogWaitTimeout: 10 * time.Millisecond,
			Peers:          peers,
			Wal:            kl.NewMemWal(),
			NodeID:         followerID,
		})
		So(err, ShouldBeNil)
		follower.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return peerCaller{followerID, db.kayakRuntime}
		}
		So(follower.Start(), ShouldBeNil)
		defer func() { _ = follower.Shutdown() }()
		start := func() {
			db, err = NewDatabase(cfg, peers, genesis)
			So(err, ShouldBeNil)
			db.kayakRuntime.TrackerNewCallerFunc = func(proto.NodeID) kayak.Caller {
				return peerCaller{leaderID, follower}
			}
		}
		start()
		defer func() { _ = db.Shutdown() }()

		var seqNo uint64
		request := func(qt types.QueryType, query string) *types.Request {
			seqNo++
			req, err := buildQuery(qt, 1, seqNo, []string{query})
			So(err, ShouldBeNil)
			return req
		}
		write := func(query string) {
			_, _, err := db.kayakRuntime.Apply(context.Background(), request(types.WriteQuery, query))
			So(err, ShouldBeNil)
		}
		write("CREATE TABLE t (v INT)")

		Convey("The follower should get the writes that the leader executed before a kill, and later ones", func() {
			var pending []*types.Request
			for i := 0; i < 3; i++ {
				pending = append(pending, request(types.WriteQuery, fmt.Sprintf("INSERT INTO t VALUES (%d)", i)))
				data, err := db.EncodePayload(pending[i])
				So(err, ShouldBeNil)
				prepare := &kt.Log{
					LogHeader: kt.LogHeader{Index: uint64(i) + 2, Type: kt.LogPrepare, Producer: leaderID}, Data: data,
				}
				So(db.kayakWal.Write(prepare), ShouldBeNil)
				So(follower.FollowerApply(leaderID, prepare), ShouldBeNil)
			}
			// Two of them have no commit logs, and the other one has not run
			for i, req := range []*types.Request{pending[2], pending[1]} {
				_, err := db.chain.WriteAt(req, uint64(i)+1, true)
				So(err, ShouldBeNil)
			}
			for i := 0; i < 2; i++ {
				So(db.Shutdown(), ShouldBeNil)
				start()
			}
			write("INSERT INTO t VALUES (3)")
			write("INSERT INTO t VALUES (4)")

			for i := 0; i < 1000 && st.Seq() < db.Seq(); i++ {
				time.Sleep(10 * time.Millisecond)
			}
			_, resp, err := st.Query(request(types.ReadQuery, "SELECT v FROM t ORDER BY rowid"), false)
			So(err, ShouldBeNil)
			So(resp.Payload.Rows, ShouldResemble, []types.ResponseRow{
				{Values: []interface{}{int64(2)}}, {Values: []interface{}{int64(1)}},
				{Values: []interface{}{int64(3)}}, {Values: []interface{}{int64(4)}},
			})
		})
	})
}

func TestRestartLeader(t *testing.T) {
	Convey("Given a leader", t, func() {
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		cfg, genesis := newDBConfig(t, server)
		peers, err := getPeers(1)
		So(err, ShouldBeNil)
		db, err := NewDatabase(cfg, peers, genesis)
		So(err, ShouldBeNil)
		defer func() { _ = db.Shutdown() }()

		var seqNo uint64
		request := func(qt types.QueryType, query string) *types.Request {
			seqNo++
			req, err := buildQuery(qt, 1, seqNo, []string{query})
			So(err, ShouldBeNil)
			return req
		}
		var writes []hash.Hash // in the order of their offsets
		write := func(query string) {
			req := request(types.WriteQuery, query)
			_, err := db.Query(req)
			So(err, ShouldBeNil)
			writes = append(writes, req.Header.Hash())
		}
		storageFile := filepath.Join(cfg.DataDir, StorageFileName)

		write("CREATE TABLE t (v INT)")
		write("INSERT INTO t VALUES (1)")
		So(db.Shutdown(), ShouldBeNil)
		old, err := os.ReadFile(storageFile)
		So(err, ShouldBeNil)
		db, err = NewDatabase(cfg, peers, genesis)
		So(err, ShouldBeNil)
		write("INSERT INTO t VALUES (2)")
		_, err = db.Query(request(types.WriteQuery, "INSERT INTO missing VALUES (1)"))
		So(err, ShouldNotBeNil)
		// Only Kayak still has the next write. The prepare log before it was rolled back.
		req := request(types.WriteQuery, "INSERT INTO t VALUES (3)")
		writes = append(writes, req.Header.Hash())
		data, err := db.EncodePayload(req)
		So(err, ShouldBeNil)
		So(db.kayakWal.Write(&kt.Log{
			LogHeader: kt.LogHeader{Index: 8, Type: kt.LogPrepare, Producer: db.nodeID}, Data: data,
		}), ShouldBeNil)
		data = nil
		for _, n := range []uint64{8, 5, 3} { // the prepare log, the last commit log, and the offset
			data = binary.BigEndian.AppendUint64(data, n)
		}
		So(db.kayakWal.Write(&kt.Log{
			LogHeader: kt.LogHeader{Index: 9, Type: kt.LogCommit, Producer: db.nodeID}, Data: data,
		}), ShouldBeNil)
		So(db.Shutdown(), ShouldBeNil)
		_, before, _, err := db.chain.FetchBlockByCount(-1)
		So(err, ShouldBeNil)

		Convey("It should execute each write once and put it in one block", func() {
			// The database has also lost a write that both the chain and Kayak have
			So(os.WriteFile(storageFile, old, 0600), ShouldBeNil)
			db, err = NewDatabase(cfg, peers, genesis)
			So(err, ShouldBeNil)
			write("INSERT INTO t VALUES (4)")
			resp, err := db.Query(request(types.ReadQuery, "SELECT v FROM t ORDER BY rowid"))
			So(err, ShouldBeNil)
			So(resp.Payload.Rows, ShouldHaveLength, 4)
			for i, row := range resp.Payload.Rows {
				So(row.Values, ShouldResemble, []interface{}{int64(i + 1)})
			}

			var published []hash.Hash
			deadline := time.Now().Add(5 * conf.GConf.SQLChainPeriod)
			for count := int32(1); len(published) < len(writes) && time.Now().Before(deadline); {
				block, _, _, err := db.chain.FetchBlockByCount(count)
				So(err, ShouldBeNil)
				if block == nil {
					time.Sleep(conf.GConf.SQLChainPeriod / 10)
					continue
				}
				for _, q := range block.QueryTxs {
					if q.Request.Header.QueryType == types.WriteQuery {
						So(q.Response.LogOffset, ShouldEqual, len(published))
						published = append(published, q.Request.Header.Hash())
					}
				}
				if count > before { // the client has got the error before the restart
					So(block.FailedReqs, ShouldBeEmpty)
				}
				count++
			}
			So(published, ShouldResemble, writes)
		})
	})
}

func TestCatchUpFirst(t *testing.T) {
	Convey("A database should run nothing before its chain has caught up", t, func() {
		defer func(period time.Duration) { conf.GConf.SQLChainPeriod = period }(conf.GConf.SQLChainPeriod)
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		conf.GConf.SQLChainPeriod = time.Hour
		rootDir, err := os.MkdirTemp("", "db_test_")
		So(err, ShouldBeNil)
		defer os.RemoveAll(rootDir)
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)

		// The other peer may have blocks of the last turns, and it cannot be reached
		peers, err := getPeers(1)
		So(err, ShouldBeNil)
		both := peers.Clone()
		both.Servers = append(both.Servers,
			proto.NodeID("0000000000000000000000000000000000000000000000000000000000000001"))
		privateKey, _, err := getKeys()
		So(err, ShouldBeNil)
		So(both.Sign(privateKey), ShouldBeNil)
		genesis, err := types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)
		genesis.SignedHeader.Timestamp = time.Now().Add(-5 * time.Hour).UTC()
		So(genesis.PackAsGenesis(), ShouldBeNil)

		cfg := &DBConfig{
			DatabaseID:       testDatabaseID,
			RootDir:          rootDir,
			DataDir:          rootDir,
			KayakMux:         kayakMuxService,
			ChainMux:         &sqlchain.MuxService{},
			MaxWriteTimeGap:  5 * time.Second,
			UpdateBlockCount: 2,
			// With kayak, a write would need the other peer
			UseEventualConsistency: true,
		}
		db, err := NewDatabase(cfg, &both, genesis)
		So(err, ShouldBeNil)
		defer func() { _ = db.Shutdown() }()

		var requests []*types.Request
		for i, query := range []string{"CREATE TABLE t (v INT)", "SELECT v FROM t"} {
			qt := []types.QueryType{types.WriteQuery, types.ReadQuery}[i]
			req, err := buildQueryWithDatabaseID(qt, 1, uint64(i), cfg.DatabaseID, []string{query})
			So(err, ShouldBeNil)
			requests = append(requests, req)
			_, err = db.Query(req)
			So(err, ShouldEqual, ErrNotCaughtUp)
		}
		apply := &kt.ApplyRequest{Instance: string(cfg.DatabaseID)}
		So(kayakMuxService.Apply(apply, nil), ShouldWrap, ErrUnknownMuxRequest)

		// Without the other peer, nothing is left to wait for
		So(db.UpdatePeers(peers), ShouldBeNil)
		for i := 0; i < 100 && !db.chain.CaughtUp(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		for _, req := range requests {
			_, err = db.Query(req)
			So(err, ShouldBeNil)
		}
		_, registered := kayakMuxService.serviceMap.Load(cfg.DatabaseID)
		So(registered, ShouldBeTrue)
	})
}

func TestFollowerRefusesWrites(t *testing.T) {
	Convey("A follower should answer reads and refuse writes in both consistency modes", t, func() {
		defer func(period time.Duration) { conf.GConf.SQLChainPeriod = period }(conf.GConf.SQLChainPeriod)
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		conf.GConf.SQLChainPeriod = time.Hour // no turn ends, so nothing is asked of the leader
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)

		peers, err := getPeers(1)
		So(err, ShouldBeNil)
		peers.Leader = proto.NodeID("0000000000000000000000000000000000000000000000000000000000000001")
		peers.Servers = append(peers.Servers, peers.Leader)
		privateKey, _, err := getKeys()
		So(err, ShouldBeNil)
		So(peers.Sign(privateKey), ShouldBeNil)

		for _, eventual := range []bool{false, true} {
			rootDir, err := os.MkdirTemp("", "db_test_")
			So(err, ShouldBeNil)
			defer os.RemoveAll(rootDir)
			genesis, err := types.CreateRandomBlock(rootHash, true)
			So(err, ShouldBeNil)
			cfg := &DBConfig{
				DatabaseID:             proto.DatabaseID(hash.THashH([]byte(rootDir)).String()),
				RootDir:                rootDir,
				DataDir:                rootDir,
				KayakMux:               kayakMuxService,
				ChainMux:               &sqlchain.MuxService{},
				MaxWriteTimeGap:        5 * time.Second,
				UpdateBlockCount:       2,
				UseEventualConsistency: eventual,
			}
			db, err := NewDatabase(cfg, peers, genesis)
			So(err, ShouldBeNil)
			defer func() { _ = db.Shutdown() }()
			for i := 0; i < 100 && !db.chain.CaughtUp(); i++ {
				time.Sleep(100 * time.Millisecond)
			}

			write, err := buildQueryWithDatabaseID(types.WriteQuery, 1, 1, cfg.DatabaseID,
				[]string{"CREATE TABLE t (v INT)"})
			So(err, ShouldBeNil)
			_, err = db.Query(write)
			So(err, ShouldWrap, kt.ErrNotLeader)
			read, err := buildQueryWithDatabaseID(types.ReadQuery, 1, 2, cfg.DatabaseID,
				[]string{"SELECT name FROM sqlite_master"})
			So(err, ShouldBeNil)
			resp, err := db.Query(read)
			So(err, ShouldBeNil)
			So(resp.Payload.Rows, ShouldBeEmpty)
		}
	})
}

func TestInitFailed(t *testing.T) {
	Convey("test database", t, func() {
		var err error
		var server *rpc.Server
		var cleanup func()
		cleanup, server, err = initNode()
		So(err, ShouldBeNil)

		defer cleanup()

		var rootDir string
		rootDir, err = os.MkdirTemp("", "db_test_")
		So(err, ShouldBeNil)

		defer os.RemoveAll(rootDir)

		// create mux service
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)

		chainMuxService, err := sqlchain.NewMuxService("sqlchain", server)
		So(err, ShouldBeNil)

		// create peers
		var peers *proto.Peers
		peers, err = getPeers(1)
		So(err, ShouldBeNil)

		// create file
		cfg := &DBConfig{
			DatabaseID:       testDatabaseID,
			DataDir:          rootDir,
			KayakMux:         kayakMuxService,
			ChainMux:         chainMuxService,
			MaxWriteTimeGap:  time.Duration(5 * time.Second),
			UpdateBlockCount: 2,
		}

		// create genesis block
		var block *types.Block
		block, err = types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)

		// broken peers configuration
		peers.Term = 2

		// create database
		_, err = NewDatabase(cfg, peers, block)
		So(err, ShouldNotBeNil)

		// invalid genesis block or database ID, no failed creation may leave goroutines behind
		block.SignedHeader.Timestamp = block.Timestamp().Add(time.Second)
		reasons := map[proto.DatabaseID]string{
			proto.DatabaseID(hash.HashH([]byte("invalid genesis")).String()): "hash value not match",
			"invalid": "failed to generate database meta prefix",
		}
		for id, reason := range reasons {
			cfg.DatabaseID = id
			goroutines := runtime.NumGoroutine()
			for i := 0; i < 5; i++ {
				_, err = NewDatabase(cfg, peers, block)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldContainSubstring, reason)
			}
			for i := 0; i < 100 && runtime.NumGoroutine() > goroutines; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			So(runtime.NumGoroutine(), ShouldBeLessThanOrEqualTo, goroutines)
		}
	})
}

func TestDatabaseRecycle(t *testing.T) {
	defer leaktest.Check(t)()
	defer kms.ClosePublicKeyStore()

	// test init/shutdown/destroy
	// test goroutine status
	Convey("test init destroy", t, func() {
		var err error
		var server *rpc.Server
		var cleanup func()
		cleanup, server, err = initNode()
		So(err, ShouldBeNil)

		defer cleanup()

		var rootDir string
		rootDir, err = os.MkdirTemp("", "db_test_")
		So(err, ShouldBeNil)

		// create mux service
		kayakMuxService, err := NewDBKayakMuxService("DBKayak", server)
		So(err, ShouldBeNil)

		chainMuxService, err := sqlchain.NewMuxService("sqlchain", server)
		So(err, ShouldBeNil)

		// create peers
		var peers *proto.Peers
		peers, err = getPeers(1)
		So(err, ShouldBeNil)

		// create file
		cfg := &DBConfig{
			DatabaseID:       testDatabaseID,
			DataDir:          rootDir,
			KayakMux:         kayakMuxService,
			ChainMux:         chainMuxService,
			MaxWriteTimeGap:  time.Duration(5 * time.Second),
			UpdateBlockCount: 2,
		}

		// create genesis block
		var block *types.Block
		block, err = types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)

		// create database
		var db *Database
		db, err = NewDatabase(cfg, peers, block)
		So(err, ShouldBeNil)

		// do some query
		var writeQuery *types.Request
		var res *types.Response
		writeQuery, err = buildQuery(types.WriteQuery, 1, 1, []string{
			"create table test (test int)",
			"insert into test values(1)",
		})
		So(err, ShouldBeNil)

		res, err = db.Query(writeQuery)
		So(err, ShouldBeNil)
		So(res.Header.RowCount, ShouldEqual, 0)

		// test select query
		var readQuery *types.Request
		readQuery, err = buildQuery(types.ReadQuery, 1, 2, []string{
			"select * from test",
		})
		So(err, ShouldBeNil)

		res, err = db.Query(readQuery)
		So(err, ShouldBeNil)

		So(res.Header.RowCount, ShouldEqual, uint64(1))
		So(res.Payload.Columns, ShouldResemble, []string{"test"})
		So(res.Payload.DeclTypes, ShouldResemble, []string{"INT"})
		So(res.Payload.Rows, ShouldNotBeEmpty)
		So(res.Payload.Rows[0].Values, ShouldNotBeEmpty)
		So(res.Payload.Rows[0].Values[0], ShouldEqual, 1)

		// destroy
		err = db.Destroy()
		So(err, ShouldBeNil)
		_, err = os.Stat(rootDir)
		So(err, ShouldNotBeNil)
	})
}

func TestDatabase_EncodePayload(t *testing.T) {
	Convey("encode and decode payload", t, func() {
		db := &Database{}
		req := &types.Request{
			Envelope: proto.Envelope{
				Version: "",
				TTL:     0,
				Expire:  0,
				NodeID: &proto.RawNodeID{
					Hash: hash.Hash{},
				},
			},
			Header: types.SignedRequestHeader{
				RequestHeader: types.RequestHeader{
					QueryType:    1,
					NodeID:       "0000000000000000000000000000000000000000000000000000000000000001",
					DatabaseID:   "1",
					ConnectionID: 1,
					SeqNo:        1,
					Timestamp:    time.Now().UTC(),
					BatchCount:   1,
					QueriesHash:  hash.Hash{},
				},
			},
			Payload: types.RequestPayload{
				Queries: []types.Query{
					{
						Pattern: "xxx",
						Args:    nil,
					},
				},
			},
		}
		encoded, err := db.EncodePayload(req)
		So(err, ShouldBeNil)
		req2, err := db.DecodePayload(encoded)
		So(err, ShouldBeNil)
		So(req.Header, ShouldResemble, req2.(*types.Request).Header)
		So(reflect.DeepEqual(req.Header, req2.(*types.Request).Header), ShouldBeTrue)
		So(reflect.DeepEqual(req.Payload, req2.(*types.Request).Payload), ShouldBeTrue)
		encoded2, err := db.EncodePayload(req)
		So(err, ShouldBeNil)
		So(encoded2, ShouldResemble, encoded)
	})
}

func TestDatabase_DecodeNilPayload(t *testing.T) {
	Convey("a nil payload is a nil request, which is neither checked nor committed", t, func() {
		db := &Database{}
		req, err := db.DecodePayload([]byte{0xc0}) // msgpack nil
		So(err, ShouldBeNil)
		So(db.Check(req), ShouldWrap, ErrInvalidRequest)
		_, err = db.Commit(req, 0, false)
		So(err, ShouldWrap, ErrInvalidRequest)
	})
}

func buildAck(res *types.Response) (ack *types.Ack, err error) {
	// get node id
	var nodeID proto.NodeID
	if nodeID, err = kms.GetLocalNodeID(); err != nil {
		return
	}

	// get private/public key
	var privateKey *asymmetric.PrivateKey

	if privateKey, _, err = getKeys(); err != nil {
		return
	}

	ack = &types.Ack{
		Header: types.SignedAckHeader{
			AckHeader: types.AckHeader{
				Response:     res.Header.ResponseHeader,
				ResponseHash: res.Header.Hash(),
				NodeID:       nodeID,
				Timestamp:    getLocalTime(),
			},
		},
	}

	err = ack.Sign(privateKey)

	return
}

func buildQuery(queryType types.QueryType, connID uint64, seqNo uint64, queries []string) (query *types.Request, err error) {
	return buildQueryEx(queryType, connID, seqNo, time.Duration(0), testDatabaseID, queries)
}

func buildQueryWithDatabaseID(queryType types.QueryType, connID uint64, seqNo uint64, databaseID proto.DatabaseID, queries []string) (query *types.Request, err error) {
	return buildQueryEx(queryType, connID, seqNo, time.Duration(0), databaseID, queries)
}

func buildQueryWithTimeShift(queryType types.QueryType, connID uint64, seqNo uint64, timeShift time.Duration, queries []string) (query *types.Request, err error) {
	return buildQueryEx(queryType, connID, seqNo, timeShift, testDatabaseID, queries)
}

func buildQueryEx(queryType types.QueryType, connID uint64, seqNo uint64, timeShift time.Duration, databaseID proto.DatabaseID, queries []string) (query *types.Request, err error) {
	// get node id
	var nodeID proto.NodeID
	if nodeID, err = kms.GetLocalNodeID(); err != nil {
		return
	}

	// get private/public key
	var privateKey *asymmetric.PrivateKey

	if privateKey, _, err = getKeys(); err != nil {
		return
	}

	tm := getLocalTime()
	tm = tm.Add(-timeShift)

	// build queries
	realQueries := make([]types.Query, len(queries))

	for i, v := range queries {
		realQueries[i].Pattern = v
	}

	query = &types.Request{
		Header: types.SignedRequestHeader{
			RequestHeader: types.RequestHeader{
				DatabaseID:   databaseID,
				QueryType:    queryType,
				NodeID:       nodeID,
				ConnectionID: connID,
				SeqNo:        seqNo,
				Timestamp:    tm,
			},
		},
		Payload: types.RequestPayload{
			Queries: realQueries,
		},
	}
	query.SetContext(context.Background())

	err = query.Sign(privateKey)

	return
}

func getPeers(term uint64) (peers *proto.Peers, err error) {
	// get node id
	var nodeID proto.NodeID
	if nodeID, err = kms.GetLocalNodeID(); err != nil {
		return
	}

	// get private/public key
	var privateKey *asymmetric.PrivateKey

	if privateKey, _, err = getKeys(); err != nil {
		return
	}

	// generate peers and sign
	peers = &proto.Peers{
		PeersHeader: proto.PeersHeader{
			Term:    term,
			Leader:  nodeID,
			Servers: []proto.NodeID{nodeID},
		},
	}
	err = peers.Sign(privateKey)
	return
}

func getKeys() (privKey *asymmetric.PrivateKey, pubKey *asymmetric.PublicKey, err error) {
	// get public key
	if pubKey, err = kms.GetLocalPublicKey(); err != nil {
		return
	}

	// get private key
	if privKey, err = kms.GetLocalPrivateKey(); err != nil {
		return
	}

	return
}
