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

package sqlchain

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"weak"

	. "github.com/smartystreets/goconvey/convey"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"

	"github.com/CovenantSQL/CovenantSQL/blockproducer/interfaces"
	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/consistent"
	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
)

var (
	testPeersNumber                 = 5
	testPeriod                      = 1 * time.Second
	testTick                        = 100 * time.Millisecond
	testQueryTTL             int32  = 10
	testDatabaseID                  = proto.DatabaseID(hash.THashH([]byte{'d', 'b'}).String())
	testPeriodNumber         int32  = 10
	testClientNumberPerChain        = 3
	testUpdatePeriod         uint64 = 2
)

type chainParams struct {
	dbfile string
	server *rpc.Server
	mux    *MuxService
	config *Config
	chain  *Chain
}

func TestIndexKey(t *testing.T) {
	for i := 0; i < 10; i++ {
		b1, err := createRandomBlock(genesisHash, false)

		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		b2, err := createRandomBlock(genesisHash, false)

		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		// Test partial order
		bi1 := newBlockNode(rand.Int31(), b1, nil)
		bi2 := newBlockNode(rand.Int31(), b2, nil)
		k1 := bi1.indexKey()
		k2 := bi2.indexKey()

		if c1, c2 := bytes.Compare(k1, k2) < 0, bi1.height < bi2.height; c1 != c2 {
			t.Fatalf("unexpected compare result: heights=%d,%d keys=%s,%s",
				bi1.height, bi2.height, hex.EncodeToString(k1), hex.EncodeToString(k2))
		}

		if c1, c2 := bytes.Compare(k1, k2) > 0, bi1.height > bi2.height; c1 != c2 {
			t.Fatalf("unexpected compare result: heights=%d,%d keys=%s,%s",
				bi1.height, bi2.height, hex.EncodeToString(k1), hex.EncodeToString(k2))
		}
	}
}

// fullStorage fails once to create a journal, when failAfter gets to 0, and to sync one after it calls failSync.
type fullStorage struct {
	storage.Storage
	failAfter int
	failSync  func()
}

type journal struct {
	storage.Writer
	disk *fullStorage
}

func (j journal) Sync() error {
	if j.disk.failSync != nil {
		j.disk.failSync()
		return syscall.EIO
	}
	return j.Writer.Sync()
}

func (s *fullStorage) Create(fd storage.FileDesc) (storage.Writer, error) {
	if fd.Type == storage.TypeJournal {
		s.failAfter--
		if s.failAfter == 0 {
			return nil, syscall.ENOSPC
		}
	}
	w, err := s.Storage.Create(fd)
	return journal{w, s}, err
}

func TestNewChainAfterFailedOpen(t *testing.T) {
	Convey("Given a chain and no open database", t, func() {
		// All chains of a process share the database, so set that of the other tests aside
		blk := blkDB
		blkDB = nil
		Reset(func() {
			if blkDB != nil {
				_ = blkDB.Close()
			}
			blkDB = blk
		})

		_, peers, err := createTestPeers(1)
		So(err, ShouldBeNil)
		genesis, err := createRandomBlock(genesisHash, true)
		So(err, ShouldBeNil)
		prefix := path.Join(t.TempDir(), "chain")
		config := &Config{
			DatabaseID:      proto.DatabaseID(hash.THashH([]byte(t.Name())).String()),
			ChainFilePrefix: prefix,
			DataFile:        prefix,
			Genesis:         genesis,
			Period:          testPeriod,
			Tick:            testTick,
			MuxService:      &MuxService{},
			Server:          peers.Servers[0],
			Peers:           peers,
			QueryTTL:        testQueryTTL,
			UpdatePeriod:    testUpdatePeriod,
		}

		Convey("It should fail while the database is locked and work after that", func() {
			lock, err := leveldb.OpenFile(prefix+"-block-state.ldb", nil)
			So(err, ShouldBeNil)
			for i := 0; i < 2; i++ {
				_, err = NewChain(config)
				So(err, ShouldWrap, syscall.EAGAIN)
			}
			So(lock.Close(), ShouldBeNil)
			chain, err := NewChain(config)
			So(err, ShouldBeNil)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should fail with a wrong key and not show it", func() {
			config.DataFile = prefix + "-encrypted?_crypto_key=key1"
			chain, err := NewChain(config)
			So(err, ShouldBeNil)
			So(chain.Stop(), ShouldBeNil)
			config.DataFile = prefix + "-encrypted?_crypto_key=key2"
			_, err = NewChain(config)
			So(err, ShouldNotBeNil)
			So(err.Error(), ShouldNotContainSubstring, "key2")
		})
		user, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		start := func(ctx context.Context) *Chain {
			chain, err := NewChainWithContext(ctx, config)
			So(err, ShouldBeNil)
			return chain
		}
		ctx := context.Background()
		request := func(qt types.QueryType, queries ...string) *types.Request {
			req := &types.Request{}
			for _, query := range queries {
				req.Payload.Queries = append(req.Payload.Queries, types.Query{Pattern: query})
			}
			req.Header.QueryType = qt
			req.Header.DatabaseID = config.DatabaseID
			So(req.Sign(user), ShouldBeNil)
			return req
		}
		write := func(chain *Chain, queries ...string) *types.QueryAsTx {
			req := request(types.WriteQuery, queries...)
			resp, err := chain.Query(req, true)
			So(err, ShouldBeNil)
			return &types.QueryAsTx{Request: req, Response: &resp.Header}
		}
		turn := 0
		// produce makes a block, which should have these writes with the first responses to them
		produce := func(chain *Chain, writes ...*types.QueryAsTx) (block *types.Block) {
			turn++
			So(chain.produceBlock(genesis.Timestamp().Add(time.Duration(turn)*config.Period)), ShouldBeNil)
			last := chain.rt.getHead().node
			So(last.height, ShouldEqual, turn)
			block, err := chain.fetchBlockByIndexKey(last.indexKey())
			So(err, ShouldBeNil)
			So(block.QueryTxs, ShouldHaveLength, len(writes))
			for i, w := range writes {
				So(block.QueryTxs[i].Request.Header.Hash(), ShouldEqual, w.Request.Header.Hash())
				So(block.QueryTxs[i].Response.Hash(), ShouldEqual, w.Response.Hash())
				So(block.QueryTxs[i].Response.LogOffset, ShouldEqual, w.Response.LogOffset)
			}
			kept, err := chain.keptWrites(chain.st.Seq())
			So(err, ShouldBeNil)
			So(kept, ShouldBeEmpty)
			return
		}
		// save saves the data file, and the chain starts with the saved one after restore
		save := func() (restore func()) {
			data, err := os.ReadFile(prefix)
			So(err, ShouldBeNil)
			return func() { So(os.WriteFile(prefix, data, 0600), ShouldBeNil) }
		}
		Convey("Its next block should have the writes from before a restart", func() {
			canceled, cancel := context.WithCancel(ctx)
			chain := start(canceled)
			writes := []*types.QueryAsTx{write(chain, "CREATE TABLE t (a INT)"), write(chain, "INSERT INTO t VALUES (1)")}
			// The chain stops while it waits for the response of a read
			_, _, err := chain.st.Query(request(types.ReadQuery, "SELECT a FROM t"), false)
			So(err, ShouldBeNil)
			cancel()
			So(chain.produceBlock(genesis.Timestamp().Add(testPeriod)), ShouldEqual, context.Canceled)
			So(chain.Stop(), ShouldBeNil)

			chain = start(ctx)
			writes = append(writes, write(chain, "INSERT INTO t VALUES (2)"))
			So(writes[2].Response.LogOffset, ShouldEqual, 2)
			produce(chain, writes...)
			produce(chain, write(chain, "INSERT INTO t VALUES (3)"))
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("A write that was kept but not committed before a kill should run at the next start", func() {
			chain := start(ctx)
			first := write(chain, "CREATE TABLE t (a INT)")
			req := request(types.WriteQuery, "INSERT INTO t VALUES (1)")
			resp := &types.Response{Header: types.SignedResponseHeader{ResponseHeader: types.ResponseHeader{
				Request: req.Header.RequestHeader, RequestHash: req.Header.Hash(), LogOffset: 1, AffectedRows: 1,
			}}}
			_, err := chain.keepWrite(req, resp)
			So(err, ShouldBeNil)
			produce(chain, first)
			So(chain.Stop(), ShouldBeNil)
			chain = start(ctx)
			last := write(chain, "INSERT INTO t VALUES (2)")
			So(last.Response.LogOffset, ShouldEqual, 2)
			produce(chain, &types.QueryAsTx{Request: req, Response: &resp.Header}, last)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should go on after LevelDB could not create a file", func() {
			disk := &fullStorage{Storage: storage.NewMemStorage()}
			conf := leveldbConf
			conf.WriteBuffer = 4 * opt.KiB
			var err error
			blkDB, err = leveldb.Open(disk, &conf)
			So(err, ShouldBeNil)
			chain := start(ctx)
			first := write(chain, "CREATE TABLE t (a TEXT)")
			// It is larger than the buffer, so LevelDB creates a journal before it, and another one after it
			insert := "INSERT INTO t VALUES ('" + strings.Repeat("a", 8*opt.KiB) + "')"
			disk.failAfter = 1
			_, err = chain.Query(request(types.WriteQuery, insert), true)
			So(err, ShouldWrap, syscall.ENOSPC)
			disk.failAfter = 2
			large := write(chain, insert)
			So(disk.failAfter, ShouldEqual, 0)
			So(chain.Stop(), ShouldBeNil)

			chain = start(ctx)
			disk.failAfter = 2
			produce(chain, first, large)
			So(disk.failAfter, ShouldEqual, 0)
			So(chain.Stop(), ShouldBeNil)

			chain = start(ctx)
			So(chain.rt.getHead().Height, ShouldEqual, 1)
			produce(chain, write(chain, "INSERT INTO t VALUES ('b')"))
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("A write that failed at the commit should not run at the next start", func() {
			config.DataFile += "?_busy_timeout=1"
			chain := start(ctx)
			first := write(chain, "CREATE TABLE t (a INT)")
			db, err := sql.Open("sqlite3", prefix)
			So(err, ShouldBeNil)
			defer func() { _ = db.Close() }()
			lock, err := db.Conn(ctx)
			So(err, ShouldBeNil)
			_, err = lock.ExecContext(ctx, "BEGIN IMMEDIATE")
			So(err, ShouldBeNil)
			// This one needs the lock only for the sequence
			_, err = chain.Query(request(types.WriteQuery, "SELECT 1"), true)
			So(err, ShouldNotBeNil)
			So(lock.Close(), ShouldBeNil)
			So(db.Close(), ShouldBeNil)
			So(chain.Stop(), ShouldBeNil)

			chain = start(ctx)
			produce(chain, first, write(chain, "INSERT INTO t VALUES (1)"))
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should lose no write after LevelDB could not sync the removal of one", func() {
			config.DataFile += "?_busy_timeout=1"
			disk := &fullStorage{Storage: storage.NewMemStorage()}
			var err error
			blkDB, err = leveldb.Open(disk, &leveldbConf)
			So(err, ShouldBeNil)
			chain := start(ctx)
			first := write(chain, "CREATE TABLE t (a INT)")
			db, err := sql.Open("sqlite3", prefix)
			So(err, ShouldBeNil)
			defer func() { _ = db.Close() }()
			lock, err := db.Conn(ctx)
			So(err, ShouldBeNil)
			_, err = lock.ExecContext(ctx, "BEGIN IMMEDIATE")
			So(err, ShouldBeNil)
			other := make(chan error, 1)
			disk.failSync = func() { // another chain waits to write
				go func() { other <- store(&leveldb.Batch{}, []byte("other"), nil) }()
				time.Sleep(10 * time.Millisecond)
			}
			// This one needs the lock only for the sequence
			_, err = chain.Query(request(types.WriteQuery, "SELECT 1"), true)
			So(err, ShouldWrap, syscall.EIO)
			disk.failSync = nil
			So(lock.Close(), ShouldBeNil)
			So(db.Close(), ShouldBeNil)
			// The next start would not find the next write
			So(<-other, ShouldWrap, leveldb.ErrReadOnly)
			_, err = chain.Query(request(types.WriteQuery, "INSERT INTO t VALUES (1)"), true)
			So(err, ShouldWrap, leveldb.ErrReadOnly)
			So(chain.Stop(), ShouldBeNil)

			So(blkDB.Close(), ShouldBeNil)
			blkDB, err = leveldb.Open(disk, &leveldbConf)
			So(err, ShouldBeNil)
			chain = start(ctx)
			produce(chain, first, write(chain, "INSERT INTO t VALUES (2)"))
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should execute the writes that its state has lost", func() {
			chain := start(ctx)
			produce(chain, write(chain, "CREATE TABLE t (a INT)"))
			So(chain.Stop(), ShouldBeNil)
			restore := save()
			chain = start(ctx)
			produce(chain, write(chain, "INSERT INTO t VALUES (1)"))
			produce(chain, write(chain, "INSERT INTO t VALUES (2)"))
			writes := []*types.QueryAsTx{write(chain, "INSERT INTO t VALUES (3)"), write(chain, "INSERT INTO t VALUES (4)")}
			So(chain.Stop(), ShouldBeNil)

			restore()
			chain = start(ctx)
			_, resp, err := chain.st.Query(request(types.ReadQuery, "SELECT a FROM t ORDER BY rowid"), false)
			So(err, ShouldBeNil)
			So(resp.Payload.Rows, ShouldResemble, []types.ResponseRow{
				{Values: []interface{}{int64(1)}}, {Values: []interface{}{int64(2)}},
				{Values: []interface{}{int64(3)}}, {Values: []interface{}{int64(4)}},
			})
			chain.st.CommitEx() // the read
			produce(chain, append(writes, write(chain, "INSERT INTO t VALUES (5)"))...)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should take back a block of its own that it has lost", func() {
			chain := start(ctx)
			w := write(chain, "CREATE TABLE t (a INT)")
			block := produce(chain, w)
			last := chain.rt.getHead().node
			So(chain.Stop(), ShouldBeNil)
			// The block and the end of the kept write were one change
			So(blkDB.Delete(utils.ConcatAll(chain.metaBlockIndex, last.indexKey()), nil), ShouldBeNil)
			_, err := chain.keepWrite(w.Request, &types.Response{Header: *w.Response})
			So(err, ShouldBeNil)

			chain = start(ctx)
			So(chain.rt.getHead().Height, ShouldEqual, 0)
			chain.rt.SetNextTurn(last.height + 1)
			So(chain.CheckAndPushNewBlock(block), ShouldBeNil)
			produce(chain, write(chain, "INSERT INTO t VALUES (1)"))
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should take a write that Kayak lacks from a block", func() {
			chain := start(ctx)
			block := produce(chain, write(chain, "CREATE TABLE t (a INT)"), write(chain, "INSERT INTO t VALUES (1)"))
			last := chain.rt.getHead().node
			next := write(chain, "INSERT INTO t VALUES (2)")
			So(chain.Stop(), ShouldBeNil)
			So(blkDB.Delete(utils.ConcatAll(chain.metaBlockIndex, last.indexKey()), nil), ShouldBeNil)
			So(blkDB.Delete(chain.writeKey(next.Response.LogOffset), nil), ShouldBeNil)
			So(os.Remove(prefix), ShouldBeNil)

			chain = start(ctx)
			_, err := chain.WriteAt(next.Request, next.Response.LogOffset, true) // from Kayak
			So(err, ShouldBeNil)
			So(chain.Seq(), ShouldEqual, 0)
			_, err = chain.writesForBlock()
			So(err, ShouldNotBeNil)
			So(err.Error(), ShouldContainSubstring, "when it can reach all others")
			chain.rt.SetNextTurn(last.height + 1)
			So(chain.CheckAndPushNewBlock(block), ShouldBeNil)
			So(chain.Seq(), ShouldEqual, 3)
			writes, err := chain.writesForBlock()
			So(err, ShouldBeNil)
			So(writes, ShouldHaveLength, 1)
			So(writes[0].Request.Header.Hash(), ShouldEqual, next.Request.Header.Hash())
			produce(chain, writes...)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should run the kept writes after a gap once Kayak has filled it", func() {
			chain := start(ctx)
			produce(chain, write(chain, "CREATE TABLE t (a INT)"))
			lost := write(chain, "INSERT INTO t VALUES (1)")
			writes := []*types.QueryAsTx{
				lost, write(chain, "INSERT INTO t VALUES (2)"), write(chain, "INSERT INTO t VALUES (3)"),
			}
			So(chain.Stop(), ShouldBeNil)
			So(blkDB.Delete(chain.writeKey(lost.Response.LogOffset), nil), ShouldBeNil)
			So(os.Remove(prefix), ShouldBeNil)
			for i := 0; i < 2; i++ { // the first time it stops before Kayak has run
				chain = start(ctx)
				So(chain.Seq(), ShouldEqual, 1)
				_, err := chain.writesForBlock()
				So(err, ShouldNotBeNil)
				if i == 0 {
					So(chain.Stop(), ShouldBeNil)
				}
			}
			_, err := chain.WriteAt(lost.Request, 1, true)
			So(err, ShouldBeNil)
			So(chain.Seq(), ShouldEqual, 4)
			kept, err := chain.writesForBlock()
			So(err, ShouldBeNil)
			So(kept, ShouldHaveLength, len(writes))
			So(kept[0].Request.Header.Hash(), ShouldEqual, lost.Request.Header.Hash())
			writes[0] = kept[0] // it has a new response, but the others have their first one
			produce(chain, append(writes, write(chain, "INSERT INTO t VALUES (4)"))...)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should not run before all writes from Kayak are in its state", func() {
			config.Period = time.Hour // no turn begins
			disk := &fullStorage{Storage: storage.NewMemStorage()}
			conf := leveldbConf
			conf.WriteBuffer = 4 * opt.KiB
			var err error
			blkDB, err = leveldb.Open(disk, &conf)
			So(err, ShouldBeNil)
			chain := start(ctx)
			write(chain, "CREATE TABLE t (a TEXT)")
			// The second one comes first, and LevelDB cannot store it when its turn has come
			large := "INSERT INTO t VALUES ('" + strings.Repeat("a", 8*opt.KiB) + "')"
			_, err = chain.WriteAt(request(types.WriteQuery, large), 2, true)
			So(err, ShouldBeNil)
			disk.failAfter = 1
			_, err = chain.WriteAt(request(types.WriteQuery, "INSERT INTO t VALUES ('b')"), 1, true)
			So(err, ShouldBeNil)
			So(chain.Seq(), ShouldEqual, 2)
			chain.Start(func() {})
			So(chain.CaughtUp(), ShouldBeTrue)
			So(chain.Seq(), ShouldEqual, 3)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should not start while the storage refuses a kept write", func() {
			config.DataFile += "?_busy_timeout=1"
			chain := start(ctx)
			writes := []*types.QueryAsTx{write(chain, "CREATE TABLE t (a INT)")}
			So(chain.Stop(), ShouldBeNil)
			restore := save()
			chain = start(ctx)
			writes = append(writes, write(chain, "INSERT INTO t VALUES (1)"))
			So(chain.Stop(), ShouldBeNil)
			restore()

			db, err := sql.Open("sqlite3", prefix)
			So(err, ShouldBeNil)
			defer func() { _ = db.Close() }()
			lock, err := db.Conn(ctx)
			So(err, ShouldBeNil)
			_, err = lock.ExecContext(ctx, "BEGIN IMMEDIATE")
			So(err, ShouldBeNil)
			_, err = NewChain(config)
			So(err, ShouldNotBeNil)
			So(err.Error(), ShouldContainSubstring, "execute kept write 1")
			So(lock.Close(), ShouldBeNil)
			So(db.Close(), ShouldBeNil)

			chain = start(ctx)
			produce(chain, append(writes, write(chain, "INSERT INTO t VALUES (2)"))...)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("A follower should run although a write of the leader fails there", func() {
			config.Period = time.Hour // no turn begins
			config.Peers.Leader = ""
			chain := start(ctx)
			_, err := chain.WriteAt(request(types.WriteQuery, "INSERT INTO missing VALUES (1)"), 0, false)
			So(err, ShouldNotBeNil)
			chain.Start(func() {})
			So(chain.CaughtUp(), ShouldBeTrue)
			So(chain.Stop(), ShouldBeNil)
		})
		Convey("It should not run without a write that is lost and in no block", func() {
			config.Period = time.Hour // no turn begins
			chain := start(ctx)
			produce(chain, write(chain, "CREATE TABLE t (a INT)", "INSERT INTO t VALUES (1)"))
			w := write(chain, "INSERT INTO t VALUES (2)", "INSERT INTO t VALUES (3)")
			last := write(chain, "INSERT INTO t VALUES (4)")
			So(chain.Stop(), ShouldBeNil)
			check := func(ok bool) {
				chain = start(ctx)
				_, err := chain.writesForBlock()
				So(err == nil, ShouldEqual, ok)
				if !ok {
					So(err.Error(), ShouldContainSubstring, "move the storage.db3 files")
				}
				chain.Start(func() {})
				So(chain.CaughtUp(), ShouldEqual, ok)
				// The other miners go on in any case
				resp := &FetchBlockResp{}
				err = (&ChainRPCService{chain: chain}).FetchBlock(config.Server, &FetchBlockReq{Height: 1}, resp)
				So(err, ShouldBeNil)
				So(resp.NextTurn, ShouldEqual, 2)
				So(chain.Stop(), ShouldBeNil)
			}
			check(true)
			for _, lost := range []*types.QueryAsTx{last, w} {
				So(blkDB.Delete(chain.writeKey(lost.Response.LogOffset), nil), ShouldBeNil)
				check(false)
			}
			// All writes of a follower are missing until the leader makes its next block
			config.Peers.Leader = ""
			check(true)
		})
	})
}

func TestCheckAndPushNewBlockSigner(t *testing.T) {
	_, peers, err := createTestPeers(2)
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	forger, _, err := asymmetric.GenSecp256k1KeyPair()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	parent := hash.THashH([]byte("parent"))
	c := &Chain{rt: &runtime{
		period: time.Minute,
		head:   &state{Head: parent},
		peers:  peers,
		server: peers.Servers[0],
	}}

	// Blocks signed by another key on behalf of this node and of the other peer, each in its turn
	for i, producer := range peers.Servers {
		c.rt.chainInitTime = time.Now().Add(-time.Duration(i+2) * time.Minute)
		c.rt.nextTurn = int32(i + 3)
		block := &types.Block{SignedHeader: types.SignedHeader{Header: types.Header{
			Producer: producer, ParentHash: parent, Timestamp: time.Now().UTC(),
		}}}
		if err = block.PackAndSignBlock(forger); err != nil {
			t.Fatalf("error occurred: %v", err)
		}
		if err = c.CheckAndPushNewBlock(block); err != ErrInvalidProducer {
			t.Errorf("unexpected error for a block of %s signed by another key: %v", producer, err)
		}
	}
}

func TestCheckAndPushNewBlockMembers(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}
	}
	_, peers, err := createTestPeers(3)
	must(err)
	peers.Leader = peers.Servers[2]
	pk, err := kms.GetLocalPrivateKey()
	must(err)
	genesis, err := createRandomBlock(genesisHash, true)
	must(err)
	genesis.SignedHeader.Timestamp = time.Now().UTC().Add(-time.Minute)
	must(genesis.PackAsGenesis())

	c, err := NewChain(&Config{
		// The chains of a process share their storage, which keeps them apart by this ID
		DatabaseID:      proto.DatabaseID(genesis.BlockHash().String()),
		ChainFilePrefix: path.Join(testDataDir, t.Name()),
		DataFile:        path.Join(t.TempDir(), "db"),
		Genesis:         genesis,
		Period:          testPeriod,
		Tick:            testTick,
		Server:          peers.Servers[0],
		Peers:           peers,
		QueryTTL:        testQueryTTL,
		UpdatePeriod:    testUpdatePeriod,
	})
	must(err)
	t.Cleanup(func() { _ = c.st.Close() })
	c.rt.SetNextTurn(2) // the turn of a follower just ended
	user, err := newRandomNode(c, true)
	must(err)

	request := func(qt types.QueryType, pattern string) *types.Request {
		req, err := user.buildQuery(qt, []types.Query{buildQuery(pattern)})
		must(err)
		return req
	}
	// newBlock returns a block that the producer of the last turn built and signed, as a peer decodes it
	newBlock := func(reqs ...*types.Request) *types.Block {
		turn := c.rt.getNextTurn() - 1
		block := &types.Block{SignedHeader: types.SignedHeader{Header: types.Header{
			Producer:   peers.Servers[turn],
			ParentHash: c.rt.getHead().Head,
			Timestamp:  genesis.Timestamp().Add(testPeriod*time.Duration(turn) + testPeriod/2),
		}}}
		var offset uint64
		for _, req := range reqs {
			resp := &types.SignedResponseHeader{ResponseHeader: types.ResponseHeader{
				Request: req.Header.RequestHeader, RequestHash: req.Header.Hash(), LogOffset: offset,
			}}
			if req.Header.QueryType == types.WriteQuery {
				offset++
			}
			must(resp.BuildHash())
			block.QueryTxs = append(block.QueryTxs, &types.QueryAsTx{Request: req, Response: resp})
		}
		must(block.PackAndSignBlock(pk))
		enc, err := utils.EncodeMsgPack(block)
		must(err)
		decoded := &types.Block{}
		must(utils.DecodeMsgPack(enc.Bytes(), decoded))
		return decoded
	}
	expectRows := func(query, expected string) {
		t.Helper()
		resp, err := c.Query(request(types.ReadQuery, query), false)
		must(err)
		if rows := fmt.Sprint(resp.Payload.Rows); rows != expected {
			t.Errorf("unexpected rows of %s: %s", query, rows)
		}
	}

	create := request(types.WriteQuery, "CREATE TABLE t (v INT)")
	insert := request(types.WriteQuery, "INSERT INTO t VALUES (1)")
	read := request(types.ReadQuery, "SELECT 1")
	if err = c.CheckAndPushNewBlock(newBlock(read, create)); !errors.Is(err, ErrInvalidProducer) {
		t.Errorf("unexpected error for a block of a follower with a write: %v", err)
	}
	expectRows("SHOW TABLES", "[]")
	if height := c.rt.getHead().Height; height != 0 {
		t.Errorf("unexpected height after a block that was refused: %d", height)
	}
	// The failed requests are not replayed
	failed := newBlock(read)
	failed.FailedReqs = []*types.Request{insert}
	must(failed.PackAndSignBlock(pk))
	if err = c.CheckAndPushNewBlock(failed); err != nil {
		t.Errorf("unexpected error for a block of a follower with a read and a failed write: %v", err)
	}

	c.rt.SetNextTurn(3) // the turn of the leader just ended
	// The producer signed this block, and another peer changed it
	changed := newBlock(create, insert, insert)
	changed.QueryTxs[1].Request.Payload.Queries[0].Pattern = "INSERT INTO t VALUES (2)"
	unsigned := request(types.WriteQuery, "INSERT INTO t VALUES (3)")
	unsigned.Header.Signature = nil
	otherDatabase := request(types.WriteQuery, "INSERT INTO t VALUES (4)")
	otherDatabase.Header.DatabaseID = testDatabaseID
	must(otherDatabase.Sign(user.PrivateKey))
	// The producer made this block in its next turn
	otherTurn := newBlock(create)
	otherTurn.SignedHeader.Timestamp = otherTurn.Timestamp().Add(3 * testPeriod)
	must(otherTurn.PackAndSignBlock(pk))

	for _, test := range []struct {
		name  string
		block *types.Block
		err   error
	}{
		{"a changed write", changed, types.ErrMerkleRootVerification},
		{"an unsigned write", newBlock(create, insert, unsigned), verifier.ErrSignatureNotMatch},
		{"a write for another database", newBlock(create, insert, otherDatabase), types.ErrDatabaseNotMatch},
		{"the time of another turn", otherTurn, ErrInvalidBlock},
	} {
		if err = c.CheckAndPushNewBlock(test.block); !errors.Is(err, test.err) {
			t.Errorf("unexpected error for a block with %s: %v", test.name, err)
		}
		// Not even the valid writes before it may have been executed
		expectRows("SHOW TABLES", "[]")
	}

	// A client sent the same write twice
	valid := newBlock(create, insert, insert)
	if err = c.CheckAndPushNewBlock(valid); err != nil {
		t.Errorf("unexpected error for a valid block: %v", err)
	}
	c.rt.SetNextTurn(4)
	if err = c.CheckAndPushNewBlock(valid); err != ErrInvalidBlock {
		t.Errorf("unexpected error for the head as the block of a later turn: %v", err)
	}
	expectRows("SELECT v FROM t", "[{[1]} {[1]}]")
}

func TestBillError(t *testing.T) {
	// The head block has a request without a signee, which billing cannot charge
	block := &types.Block{QueryTxs: []*types.QueryAsTx{{
		Request:  &types.Request{},
		Response: &types.SignedResponseHeader{},
	}}}
	c := &Chain{
		updatePeriod: 1,
		addr:         &proto.AccountAddress{},
		rt: &runtime{
			chainInitTime: time.Now(),
			period:        time.Second,
			head:          &state{node: newBlockNode(1, block, nil), Height: 1},
			server:        proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			total:         1,
		},
	}
	// Height 1 is a billing height in the turn of this node
	c.bill(1)
}

func TestBillingFailedRequest(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := &Chain{
		databaseID: testDatabaseID,
		rt: &runtime{
			chainInitTime: time.Now(),
			period:        time.Second,
			head:          &state{},
			server:        proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			total:         1,
		},
	}
	user, err := newRandomNode(c, true)
	must(err)
	minerA, err := newRandomNode(c, true)
	must(err)
	addrA, err := crypto.PubKeyHash(minerA.PublicKey)
	must(err)
	minerB, err := newRandomNode(c, false)
	must(err)
	addrB, err := crypto.PubKeyHash(minerB.PublicKey)
	must(err)

	// Miner B reports a failed request of the user, then miner A a write that it answered
	failed, err := user.buildQuery(types.ReadQuery, []types.Query{buildQuery("SELECT * FROM missing")})
	must(err)
	older := &types.Block{FailedReqs: []*types.Request{failed}}
	must(older.PackAndSignBlock(minerB.PrivateKey))
	write, err := user.buildQuery(types.WriteQuery, []types.Query{buildQuery("INSERT INTO t VALUES (1), (2)")})
	must(err)
	newer := &types.Block{QueryTxs: []*types.QueryAsTx{{
		Request: write,
		Response: &types.SignedResponseHeader{ResponseHeader: types.ResponseHeader{
			ResponseAccount: addrA,
			AffectedRows:    2,
		}},
	}}}
	newer.SignedHeader.ParentHash = *older.BlockHash()
	must(newer.PackAndSignBlock(minerA.PrivateKey))

	ub, err := c.billing(2, newBlockNode(2, newer, newBlockNode(1, older, nil)))
	must(err)
	if len(ub.Users) != 1 {
		t.Fatalf("unexpected number of users: %d", len(ub.Users))
	}
	if cost := ub.Users[0].Cost; cost != 3 {
		t.Errorf("unexpected cost: %d", cost)
	}
	incomes := make(map[proto.AccountAddress]uint64)
	for _, m := range ub.Users[0].Miners {
		incomes[m.Miner] = m.Income
	}
	if len(incomes) != 2 || incomes[addrA] != 2 || incomes[addrB] != 1 {
		t.Errorf("unexpected incomes: %v", incomes)
	}
}

// newTestChains creates the chains of num peers, each with its own RPC server, which find each other.
// It does not start them.
func newTestChains(t *testing.T, databaseID proto.DatabaseID, num int) []*chainParams {
	t.Helper()
	return newTestChainsWithLeader(t, databaseID, num, 0)
}

func newTestChainsWithLeader(t *testing.T, databaseID proto.DatabaseID, num, leader int) []*chainParams {
	t.Helper()
	// Create genesis block
	genesis, err := createRandomBlock(genesisHash, true)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	// Create peer list: num miners + 1 block producer
	nis, peers, err := createTestPeers(num + 1)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	for i, p := range peers.Servers {
		t.Logf("peer #%d: %s", i, p)
	}

	// Create config info from created nodes
	bpinfo := &conf.BPInfo{
		PublicKey: testPubKey,
		NodeID:    peers.Servers[num],
		Nonce:     nis[num].Nonce,
	}
	knownnodes := make([]proto.Node, 0, num+1)

	for i, v := range peers.Servers {
		knownnodes = append(knownnodes, proto.Node{
			ID: v,
			Role: func() proto.ServerRole {
				if i < num {
					return proto.Miner
				}
				return proto.Leader
			}(),
			Addr:      "",
			PublicKey: testPubKey,
			Nonce:     nis[i].Nonce,
		})
	}

	// Rip BP from peer list
	peers.Servers = peers.Servers[:num]
	peers.Leader = peers.Servers[leader]

	// Create sql-chain instances
	chains := make([]*chainParams, num)

	for i := range chains {
		// Combine data file path
		dbfile := path.Join(testDataDir, fmt.Sprintf("%s-%02d", t.Name(), i))

		// Create new RPC server
		server := rpc.NewServer()

		if err = server.InitRPCServer("127.0.0.1:0", testPrivKeyFile, testMasterKey); err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		go server.Serve()
		t.Cleanup(server.Stop)

		// Create multiplexing service from RPC server
		mux, err := NewMuxService(route.SQLChainRPCName, server)

		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		// Create chain instance
		config := &Config{
			DatabaseID:      databaseID,
			ChainFilePrefix: dbfile,
			DataFile:        dbfile,
			Genesis:         genesis,
			Period:          testPeriod,
			Tick:            testTick,
			MuxService:      mux,
			Server:          peers.Servers[i],
			Peers:           peers,
			QueryTTL:        testQueryTTL,
			UpdatePeriod:    testUpdatePeriod,
		}
		chain, err := NewChain(config)

		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		// Set chain parameters
		chains[i] = &chainParams{
			dbfile: dbfile,
			server: server,
			mux:    mux,
			config: config,
			chain:  chain,
		}

	}

	// Create a master BP for RPC test
	bpsvr := rpc.NewServer()

	if err = bpsvr.InitRPCServer("127.0.0.1:0", testPrivKeyFile, testMasterKey); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	go bpsvr.Serve()
	t.Cleanup(bpsvr.Stop)

	// Create global config and initialize route table
	knownnodes[num].Addr = bpsvr.Listener.Addr().String()

	for i, v := range chains {
		knownnodes[i].Addr = v.server.Listener.Addr().String()
	}

	conf.GConf = &conf.Config{
		UseTestMasterKey: true,
		GenerateKeyPair:  false,
		WorkingRoot:      testDataDir,
		PubKeyStoreFile:  "public.keystore",
		PrivateKeyFile:   "private.key",
		DHTFileName:      "dht.db",
		ListenAddr:       bpsvr.Listener.Addr().String(),
		ThisNodeID:       bpinfo.NodeID,
		ValidDNSKeys: map[string]string{
			"koPbw9wmYZ7ggcjnQ6ayHyhHaDNMYELKTqT+qRGrZpWSccr/lBcrm10Z1PuQHB3Azhii+sb0PYFkH1ruxLhe5g==": "cloudflare.com",
			"mdsswUyr3DPW132mOi8V9xESWE8jTo0dxCjjnopKl+GqJxpVXckHAeF+KkxLbxILfDLUT0rAK9iUzy1L53eKGQ==": "cloudflare.com",
		},
		MinNodeIDDifficulty: 2,
		DNSSeed: conf.DNSSeed{
			EnforcedDNSSEC: false,
			DNSServers: []string{
				"1.1.1.1",
				"202.46.34.74",
				"202.46.34.75",
				"202.46.34.76",
			},
		},
		BP:         bpinfo,
		KnownNodes: knownnodes,
	}

	// The nodes are the same in every test, but not their servers
	_ = rpc.GetSessionPoolInstance().Close()

	// Start BP
	if dht, err := route.NewDHTService(testDHTStoreFile, new(consistent.KMSStorage), true); err != nil {
		t.Fatalf("error occurred: %v", err)
	} else if err = bpsvr.RegisterService(route.DHTRPCName, dht); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	for _, n := range conf.GConf.KnownNodes {
		rawNodeID := n.ID.ToRawNodeID()
		if err = route.SetNodeAddrCache(rawNodeID, n.Addr); err != nil {
			t.Fatalf("error occurred: %v", err)
		}
		node := &proto.Node{
			ID:        n.ID,
			Addr:      n.Addr,
			PublicKey: n.PublicKey,
			Nonce:     n.Nonce,
			Role:      n.Role,
		}

		if err = kms.SetNode(node); err != nil {
			t.Fatalf("error occurred: %v", err)
		}
	}
	return chains
}

func TestMultiChain(t *testing.T) {
	//log.SetLevel(log.InfoLevel)
	chains := newTestChains(t, testDatabaseID, testPeersNumber)

	// Test chain data reloading before exit
	for _, v := range chains {
		defer func(p *chainParams) {
			if chain, err := NewChain(p.config); err != nil {
				t.Errorf("error occurred: %v", err)
			} else {
				t.Logf("load chain from file %s: head = %s height = %d",
					p.dbfile, chain.rt.getHead().Head, chain.rt.getHead().Height)
			}
		}(v)
	}

	// Start all chain instances
	for _, v := range chains {
		v.chain.Start(func() {})
		defer func(c *Chain) {
			// Stop chain main process before exit
			_ = c.Stop()
		}(v.chain)
	}

	// Should be able to fetch all acks in all peers
	for _, v := range chains {
		defer func(c *Chain) {
			var ch = c.rt.getHead().Height
			for i := int32(0); i <= ch; i++ {
				var node *blockNode
				if node = c.rt.getHead().node.ancestor(i); node == nil {
					t.Logf("block at height %d not found in peer %s, continue",
						i, c.rt.getPeerInfoString())
					continue
				}
				block := node.load()
				if block == nil {
					var err error
					if block, err = c.FetchBlock(node.height); err != nil || block == nil {
						t.Errorf("failed to load block %v at height %d in peer %s: %v",
							block.BlockHash(), i, c.rt.getPeerInfoString(), err)
						continue
					}
				}
				t.Logf("checking block %v at height %d in peer %s",
					block.BlockHash(), i, c.rt.getPeerInfoString())
			}
		}(v.chain)
	}

	// Create table
	cli, err := newRandomNode(chains[0].chain, true)
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	req, err := cli.buildQuery(types.WriteQuery, []types.Query{
		buildQuery(`CREATE TABLE t1 (k INT, v TEXT, PRIMARY KEY(k))`),
		buildQuery(`INSERT INTO t1 (k, v) VALUES (?, ?), (?, ?), (?, ?), (?, ?), (?, ?)`,
			1, "v1", 2, "v2", 3, "v3", 4, "v4", 5, "v5",
		),
	})
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	if err = cli.sendQuery(req); err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	for _, v := range chains[1:] {
		if _, _, err = v.chain.st.Query(req, false); err != nil {
			t.Fatalf("error occurred: %v", err)
		}
	}

	// Create some random clients to push new queries
	for i, v := range chains {
		sC := make(chan struct{})
		wg := &sync.WaitGroup{}

		for j := 0; j < testClientNumberPerChain; j++ {
			cli, err := newRandomNode(v.chain, i == 0)

			if err != nil {
				t.Fatalf("error occurred: %v", err)
			}

			wg.Add(1)
			go func(c *Chain, p *nodeProfile) {
				defer wg.Done()
			foreverLoop:
				for {
					select {
					case <-sC:
						break foreverLoop
					default:
						var err error
						// Send a random query
						if rand.Intn(10) != 0 {
							err = cli.query(types.ReadQuery, []types.Query{
								buildQuery(`SELECT v FROM t1 WHERE k=?`, rand.Intn(5)),
							}, rand.Intn(10) != 0)
							if err != nil {
								t.Errorf("error occurred: %v", err)
							}
						} else {
							err = cli.query(types.ReadQuery, []types.Query{
								buildQuery(`XXX`),
							}, false)
						}
					}
				}
			}(v.chain, cli)
		}

		defer func() {
			// Quit client goroutines
			close(sC)
			wg.Wait()
		}()
	}

	time.Sleep(time.Duration(testPeriodNumber) * testPeriod)
}

// waitFor polls cond until it holds, and fails the test when that takes too long.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * testPeriod); !cond(); time.Sleep(testTick / 10) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

// TestSlowProducer checks that the chain does not fork if a producer needs longer for its block than
// its turn lasts.
func TestSlowProducer(t *testing.T) {
	const num = 3
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), num)
	for _, v := range chains {
		v.chain.Start(func() {})
		t.Cleanup(func() { _ = v.chain.Stop() })
	}
	slow, next := chains[0].chain, chains[1].chain
	height := func() int32 { return slow.rt.getHeightFromTime(slow.rt.now()) }
	// turnAfter returns the first turn of a peer after the current one
	turnAfter := func(index int32) int32 {
		h := height() + 1
		return h + (index-h%num+num)%num
	}
	request := func(c *Chain) *types.Request {
		user, err := newRandomNode(c, true)
		if err != nil {
			t.Fatal(err)
		}
		req, err := user.buildQuery(types.ReadQuery, []types.Query{buildQuery("SELECT 1")})
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	// The slow producer takes this query into its block, but has to wait for the response
	slowReq := request(slow)
	tracker, resp, err := slow.st.Query(slowReq, true)
	if err != nil {
		t.Fatal(err)
	}
	turn := turnAfter(0)
	waitFor(t, "the turn of the slow producer", func() bool { return height() >= turn })
	// The next producer has something for a block as well
	nextReq := request(next)
	if _, err = next.Query(nextReq, true); err != nil {
		t.Fatal(err)
	}
	turn = turnAfter(1)
	waitFor(t, "the end of the next turn", func() bool { return height() > turn })
	if err = resp.BuildHash(); err != nil {
		t.Fatal(err)
	}
	tracker.UpdateResp(resp)

	for i, v := range chains {
		waitFor(t, fmt.Sprintf("both blocks on chain %d", i), func() bool {
			found := make(map[hash.Hash]bool)
			for n := v.chain.rt.getHead().node; n != nil; n = n.parent {
				b, err := v.chain.fetchBlockByIndexKey(n.indexKey())
				if err != nil {
					t.Fatal(err)
				}
				for _, q := range b.QueryTxs {
					found[q.Request.Header.Hash()] = true
				}
			}
			return found[slowReq.Header.Hash()] && found[nextReq.Header.Hash()]
		})
	}
}

// stopClock lets the clock of c stand in the given turn, which must happen before c starts.
func stopClock(c *Chain, turn int32) {
	c.rt.period = time.Hour
	c.rt.updateTime(c.rt.chainInitTime.Add(time.Duration(turn)*time.Hour + time.Minute))
}

// query runs a query of a new user on c.
func query(t *testing.T, c *Chain, qt types.QueryType, patterns ...string) *types.Response {
	t.Helper()
	user, err := newRandomNode(c, true)
	if err != nil {
		t.Fatal(err)
	}
	queries := make([]types.Query, len(patterns))
	for i, pattern := range patterns {
		queries[i] = buildQuery(pattern)
	}
	req, err := user.buildQuery(qt, queries)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Query(req, true)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestReadRowsAreFreed checks that the rows of a read do not stay in memory until there is a block or an
// ack.
func TestReadRowsAreFreed(t *testing.T) {
	c := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 1)[0].chain
	t.Cleanup(func() { _ = c.Stop() })
	resp := query(t, c, types.ReadQuery, "SELECT 1")
	if err := c.AddResponse(&resp.Header); err != nil {
		t.Fatal(err)
	}
	freed := weak.Make(resp)
	resp = nil
	goruntime.GC()
	if freed.Value() != nil {
		t.Error("the response is still in memory")
	}
	if _, reads := c.st.CommitEx(); len(reads) != 1 || !reads[0].Ready() {
		t.Errorf("unexpected reads for the next block: %v", reads)
	}
}

// TestLateBlock checks that a peer takes the block of a producer that has told it before, in the same
// turn, that it has none.
func TestLateBlock(t *testing.T) {
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2)
	other, producer := chains[0].chain, chains[1].chain
	settled := make(chan struct{}, 2)
	for _, v := range []*Chain{producer, other} {
		stopClock(v, 1)
		v.Start(func() { settled <- struct{}{} })
	}
	for _, v := range chains {
		t.Cleanup(func() { _ = v.chain.Stop() })
	}
	<-settled
	<-settled
	query(t, producer, types.ReadQuery, "SELECT 1")
	if err := producer.produceBlock(producer.rt.now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the late block", func() bool { return other.rt.getHead().Head == producer.rt.getHead().Head })
}

// TestLateBlockAtTurnEnd checks that a peer asks a producer that has told it that it has no block again
// before it runs the next turn.
func TestLateBlockAtTurnEnd(t *testing.T) {
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2)
	other, producer := chains[0].chain, chains[1].chain
	for _, v := range []*Chain{producer, other} {
		stopClock(v, 1)
		v.rt.startService(v)
		t.Cleanup(func() { _ = v.Stop() })
	}
	producer.settled.Store(true)
	producer.caughtUp.Store(true)
	producer.runCurrentTurn()
	if !other.catchUp() || other.rt.getHead().Height != 0 {
		t.Fatal("the turn without a block is not settled")
	}
	query(t, producer, types.ReadQuery, "SELECT 1")
	if err := producer.produceBlock(producer.rt.now()); err != nil {
		t.Fatal(err)
	}
	other.rt.updateTime(other.rt.now().Add(time.Hour))
	other.catchUp()
	if other.rt.getHead().Head != producer.rt.getHead().Head {
		t.Errorf("the next turn ran without the late block: head = %d", other.rt.getHead().Height)
	}
}

// TestStartAfterBlock checks that a peer runs no new write before those in the blocks of the turns that
// have begun, also if the last one begins while the peer waits for an answer.
func TestStartAfterBlock(t *testing.T) {
	const create = "CREATE TABLE IF NOT EXISTS t (v INT)"
	chains := newTestChainsWithLeader(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 3, 2) // the producer has a write
	starting, silent, producer := chains[0].chain, chains[1].chain, chains[2].chain
	for i, v := range []*Chain{starting, silent, producer} {
		stopClock(v, max(1, int32(i)))
		t.Cleanup(func() { _ = v.Stop() })
	}
	// There was no block in turn 1, and the producer has made that of turn 2
	silent.rt.startService(silent)
	silent.rt.SetNextTurn(2)
	silent.settled.Store(true)
	producer.rt.startService(producer)
	query(t, producer, types.WriteQuery, create, "INSERT INTO t VALUES (1)")
	if err := producer.produceBlock(producer.rt.now()); err != nil {
		t.Fatal(err)
	}
	silent.rt.peersMutex.Lock() // holds up its answer
	started := make(chan struct{})
	starting.Start(func() {
		query(t, starting, types.WriteQuery, create, "INSERT INTO t VALUES (2)")
		close(started)
	})
	starting.rt.updateTime(starting.rt.now().Add(time.Hour))
	silent.rt.peersMutex.Unlock()
	<-started
	waitFor(t, "the block", func() bool { return starting.rt.getHead().Height == 2 })
	rows := fmt.Sprint(query(t, starting, types.ReadQuery, "SELECT v FROM t").Payload.Rows)
	if rows != "[{[1]} {[2]}]" {
		t.Errorf("unexpected rows: %s", rows)
	}
}

// heldPeer is a peer that holds up its answers.
type heldPeer struct {
	called, release chan struct{}
	billings        chan *types.UpdateBilling
}

// newHeldPeer starts a heldPeer in place of the given node.
func newHeldPeer(t *testing.T, id proto.NodeID, service string) *heldPeer {
	t.Helper()
	p := &heldPeer{
		called:   make(chan struct{}),
		release:  make(chan struct{}),
		billings: make(chan *types.UpdateBilling, 2),
	}
	server := rpc.NewServer()
	if err := server.InitRPCServer("127.0.0.1:0", testPrivKeyFile, testMasterKey); err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterService(service, p); err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	t.Cleanup(server.Stop)
	if err := route.SetNodeAddrCache(id.ToRawNodeID(), server.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *heldPeer) hold() error {
	select {
	case p.called <- struct{}{}:
	case <-p.release:
	}
	<-p.release
	return nil
}

// FetchBlock is called by sql-chains.
func (p *heldPeer) FetchBlock(*MuxFetchBlockReq, *MuxFetchBlockResp) error { return p.hold() }

// NextAccountNonce is called for a billing.
func (p *heldPeer) NextAccountNonce(*types.NextAccountNonceReq, *types.NextAccountNonceResp) error {
	return p.hold()
}

// AddTx takes a billing.
func (p *heldPeer) AddTx(req *types.AddTxReq, _ *types.AddTxResp) error {
	p.billings <- req.Tx.(*interfaces.TransactionWrapper).Unwrap().(*types.UpdateBilling)
	return nil
}

// TestBillOnce checks that a turn sends the billing up to the turn before, and that the next billing
// does not wait for it.
func TestBillOnce(t *testing.T) {
	c := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 1)[0].chain
	bp := newHeldPeer(t, conf.GConf.BP.NodeID, route.BlockProducerRPCName)
	rpc.SetCurrentBP(conf.GConf.BP.NodeID)
	t.Cleanup(func() { rpc.SetCurrentBP("") })
	c.updatePeriod = 1
	stopClock(c, 5)
	c.rt.SetNextTurn(5)
	c.runCurrentTurn()
	<-bp.called
	left := make(chan struct{})
	go func() {
		c.bill(5)
		close(left)
	}()
	select {
	case <-left:
	case <-time.After(testPeriod):
		t.Error("a second billing runs")
	}
	close(bp.release)
	if to := (<-bp.billings).Range.To; to != 4 {
		t.Errorf("unexpected end of the billing: %d", to)
	}
	<-left
	_ = c.Stop()
}

// TestClockSetBack checks that a turn that has begun when the last one is being settled, but not anymore
// afterwards, does not run before it begins again.
func TestClockSetBack(t *testing.T) {
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2)
	c := chains[0].chain
	t.Cleanup(func() { _ = c.Stop() })
	peer := newHeldPeer(t, chains[1].config.Server, route.SQLChainRPCName)
	stopClock(c, 2)
	c.rt.SetNextTurn(2)
	c.caughtUp.Store(true)
	query(t, c, types.ReadQuery, "SELECT 1")
	go func() {
		<-peer.called
		c.rt.updateTime(c.rt.now().Add(-time.Hour))
		close(peer.release)
	}()
	c.catchUp()
	if head, next := c.rt.getHead().Height, c.rt.getNextTurn(); head != 0 || next != 2 {
		t.Errorf("unexpected turn: head = %d, next turn = %d", head, next)
	}
	c.rt.updateTime(c.rt.now().Add(time.Hour))
	c.catchUp()
	if head := c.rt.getHead().Height; head != 2 {
		t.Errorf("unexpected height of the block: %d", head)
	}
}

// TestSilentPeer checks that neither Start nor Stop waits for a peer that does not answer a call.
func TestSilentPeer(t *testing.T) {
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2)
	c := chains[0].chain
	silent := newHeldPeer(t, chains[1].config.Server, route.SQLChainRPCName)
	stopClock(c, 1)
	stopped := make(chan struct{})
	go func() {
		c.Start(func() { t.Error("caught up without an answer") })
		<-silent.called
		_ = c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * testPeriod):
		t.Error("timeout waiting for Start and Stop")
	}
	close(silent.release)
	<-stopped
}

// TestStopBeforeTurn checks that a peer that is stopped while it asks about the last turn does not run
// the next one, also if another peer has settled the last one.
func TestStopBeforeTurn(t *testing.T) {
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 3)
	c, settled := chains[0].chain, chains[1].chain
	silent := newHeldPeer(t, chains[2].config.Server, route.SQLChainRPCName)
	settled.settled.Store(true)
	settled.rt.SetNextTurn(5)
	settled.rt.startService(settled)
	t.Cleanup(func() { _ = settled.Stop() })
	stopClock(c, 4)
	c.rt.SetNextTurn(4) // the last one was its own
	stopped := make(chan struct{})
	go func() {
		<-silent.called
		_ = c.Stop()
		close(stopped)
	}()
	c.catchUp()
	<-stopped
	close(silent.release)
	if next := c.rt.getNextTurn(); next != 4 {
		t.Errorf("the turn ran after the stop: next turn = %d", next)
	}
}

// TestLostBlock checks that a peer that has lost its data runs the writes in its own blocks again, and
// that the next producer does not go on without such a block meanwhile.
func TestLostBlock(t *testing.T) {
	chains := newTestChainsWithLeader(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 3, 1) // the producer has a write
	other, producer, next := chains[0].chain, chains[1].chain, chains[2].chain
	config := *chains[1].config
	config.DataFile += "-empty"
	restarted, err := NewChain(&config) // before there is a block, because the chains share their storage
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*Chain{other, producer, restarted} {
		stopClock(v, 1)
	}
	producer.rt.startService(producer)
	query(t, producer, types.WriteQuery, "CREATE TABLE t (v INT)", "INSERT INTO t VALUES (1)")
	if err = producer.produceBlock(producer.rt.now()); err != nil {
		t.Fatal(err)
	}
	other.Start(func() {})
	t.Cleanup(func() { _ = other.Stop() })
	waitFor(t, "the block", func() bool { return other.rt.getHead().Height == 1 })
	_ = producer.Stop()

	// The producer runs its turn again, but has not asked the others yet
	restarted.rt.startService(restarted)
	restarted.runCurrentTurn()
	stopClock(next, 2)
	t.Cleanup(func() { _ = next.Stop() })
	next.rt.startService(next)
	next.runCurrentTurn()
	if settled, err := next.settleTurn(); !settled || err != nil || next.rt.getHead().Height != 1 {
		t.Errorf("settled = %v, err = %v, head = %d", settled, err, next.rt.getHead().Height)
	}

	started := make(chan struct{})
	restarted.Start(func() { close(started) })
	t.Cleanup(func() { _ = restarted.Stop() })
	<-started
	rows := fmt.Sprint(query(t, restarted, types.ReadQuery, "SELECT v FROM t").Payload.Rows)
	if rows != "[{[1]}]" {
		t.Errorf("unexpected rows: %s", rows)
	}
}

// TestBlockNotAdded checks that a peer that fails to add a valid block asks for it again and does not go
// on without it, also if the turn of the block is over.
func TestBlockNotAdded(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// All chains of a process share the database, so set that of the other tests aside
	blk, disk := blkDB, storage.NewMemStorage()
	open := func() {
		var err error
		blkDB, err = leveldb.Open(disk, &leveldbConf)
		must(err)
	}
	open()
	t.Cleanup(func() {
		_ = blkDB.Close()
		blkDB = blk
	})
	chains := newTestChainsWithLeader(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2, 1) // the producer has writes
	c, producer := chains[0].chain, chains[1].chain
	stopClock(producer, 1)
	producer.rt.startService(producer)
	t.Cleanup(func() { _ = producer.Stop() })
	query(t, producer, types.WriteQuery, "CREATE TABLE t (v INT)", "INSERT INTO t VALUES (1)")
	must(producer.produceBlock(producer.rt.now()))
	stopClock(c, 2)
	c.rt.SetNextTurn(2)
	t.Cleanup(func() { _ = c.Stop() })
	block, err := producer.FetchBlock(1)
	must(err)

	// Not with a call to the producer, which can bring its key back
	node, err := kms.GetNodeInfo(block.Producer())
	must(err)
	must(kms.DelNode(node.ID))
	if err = c.CheckAndPushNewBlock(block); !errors.Is(err, ErrBlockNotAdded) {
		t.Errorf("unexpected error without the key of the producer: %v", err)
	}
	must(kms.SetNode(node))

	db, err := sql.Open("sqlite3", chains[0].config.DataFile)
	must(err)
	defer func() { _ = db.Close() }()
	_, err = db.Exec("CREATE TABLE t (v INT)")
	must(err)
	if settled, err := c.settleTurn(); settled || !errors.Is(err, ErrBlockNotAdded) || c.rt.getNextTurn() != 2 {
		t.Errorf("the writes fail: settled = %v, err = %v, next turn = %d", settled, err, c.rt.getNextTurn())
	}
	_, err = db.Exec("DROP TABLE t")
	must(err)

	// Both nodes store the block under this key
	key := utils.ConcatAll(producer.metaBlockIndex, producer.rt.getHead().node.indexKey())
	stored, err := blkDB.Get(key, nil)
	must(err)
	must(blkDB.Delete(key, nil))
	must(blkDB.SetReadOnly())
	if err = c.CheckAndPushNewBlock(block); !errors.Is(err, ErrBlockNotAdded) || c.rt.getHead().Height != 0 {
		t.Errorf("the block cannot be stored: err = %v, head = %d", err, c.rt.getHead().Height)
	}
	must(blkDB.Close())
	open()
	must(blkDB.Put(key, stored, nil))

	if settled, err := c.settleTurn(); !settled || err != nil || c.rt.getHead().Height != 1 {
		t.Errorf("settled = %v, err = %v, head = %d", settled, err, c.rt.getHead().Height)
	}
	if rows := fmt.Sprint(query(t, c, types.ReadQuery, "SELECT v FROM t").Payload.Rows); rows != "[{[1]}]" {
		t.Errorf("unexpected rows: %s", rows)
	}
}

// TestStartInOwnTurn checks that a peer that has lost its last block, but not the writes in it, makes no
// other block in the same turn.
func TestStartInOwnTurn(t *testing.T) {
	chains := newTestChainsWithLeader(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 2, 1) // the producer has a write
	other, producer := chains[0].chain, chains[1].chain
	config := *chains[1].config
	config.DataFile += "-restarted"
	restarted, err := NewChain(&config) // before there is a block, because the chains share their storage
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*Chain{other, producer, restarted} {
		stopClock(v, 1)
	}
	producer.rt.startService(producer)
	query(t, producer, types.WriteQuery, "CREATE TABLE t (v INT)")
	if err = producer.produceBlock(producer.rt.now()); err != nil {
		t.Fatal(err)
	}
	other.Start(func() {})
	t.Cleanup(func() { _ = other.Stop() })
	waitFor(t, "the block", func() bool { return other.rt.getHead().Height == 1 })
	_ = producer.Stop()

	query(t, restarted, types.WriteQuery, "CREATE TABLE t (v INT)")
	started := make(chan struct{})
	restarted.Start(func() { close(started) })
	t.Cleanup(func() { _ = restarted.Stop() })
	<-started
	if head := other.rt.getHead().Head; restarted.rt.getHead().Head != head {
		t.Fatal("the chain has forked")
	}
	// It makes one in its next turn
	query(t, restarted, types.WriteQuery, "INSERT INTO t VALUES (1)")
	for _, v := range []*Chain{other, restarted} {
		v.rt.updateTime(v.rt.now().Add(2 * time.Hour))
	}
	waitFor(t, "the next block", func() bool { return other.rt.getHead().Height == 3 })
}

// TestExpiredAfterStart checks that a chain that starts with the block of the present turn, so that it
// has no turn to run, does not take the response to an expired query.
func TestExpiredAfterStart(t *testing.T) {
	turn := testQueryTTL + 2
	p := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 1)[0]
	stopClock(p.chain, turn)
	query(t, p.chain, types.ReadQuery, "SELECT 1")
	if err := p.chain.produceBlock(p.chain.rt.now()); err != nil {
		t.Fatal(err)
	}
	_ = p.chain.Stop()

	p.config.Period = time.Hour
	c, err := NewChain(p.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	stopClock(c, turn)
	expired := &types.SignedResponseHeader{}
	expired.Request.Timestamp = c.rt.chainInitTime
	started := make(chan struct{})
	c.Start(func() {
		err = c.AddResponse(expired)
		close(started)
	})
	<-started
	if !errors.Is(err, ErrQueryExpired) {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestSettleTurn asks two peers in different states for the block of height 3.
func TestSettleTurn(t *testing.T) {
	const period = time.Hour
	type peer struct {
		absent, down bool // does not know the chain, refuses the call
		nextTurn     int32
		producing    bool
		starting     bool    // has not caught up
		blocks       []int32 // of the producer
		synced       bool    // has the blocks of the producer
	}
	chains := newTestChains(t, proto.DatabaseID(hash.THashH([]byte(t.Name())).String()), 3)
	for _, v := range chains {
		t.Cleanup(func() { _ = v.chain.Stop() })
	}
	genesis := chains[0].chain.rt.getHead()
	c := chains[2].chain
	for _, test := range []struct {
		name            string
		current         int32
		producer, other peer
		settled         bool
		err             bool
		nextTurn, head  int32
	}{
		{name: "the producer has no block", current: 3, settled: true, nextTurn: 4,
			producer: peer{nextTurn: 4}, other: peer{nextTurn: 4}},
		{name: "the producer has not begun", current: 3, nextTurn: 4,
			producer: peer{nextTurn: 3}, other: peer{nextTurn: 4}},
		{name: "the producer has not begun when its turn is over", current: 4, settled: true, nextTurn: 4,
			producer: peer{nextTurn: 3}, other: peer{nextTurn: 4}},
		{name: "the producer is not done when its turn is over", current: 9, nextTurn: 4,
			producer: peer{nextTurn: 3, producing: true}, other: peer{nextTurn: 4}},
		{name: "the producer is behind", current: 4, settled: true, nextTurn: 4,
			producer: peer{nextTurn: 1}, other: peer{nextTurn: 4}},
		{name: "the producer does not know the chain", current: 9, err: true, nextTurn: 4,
			producer: peer{absent: true}, other: peer{nextTurn: 4}},
		{name: "the producer does not know the chain, and the other peer knows that it had no block",
			current: 9, settled: true, err: true, nextTurn: 4,
			producer: peer{absent: true}, other: peer{nextTurn: 5}},
		{name: "the producer is behind, and the other peer does not know the chain", current: 9,
			err: true, nextTurn: 4,
			producer: peer{nextTurn: 1}, other: peer{absent: true}},
		{name: "the producer is down", current: 9, err: true, nextTurn: 4,
			producer: peer{down: true}, other: peer{nextTurn: 4}},
		{name: "the producer is down, and the other peer knows that it had no block", current: 9,
			settled: true, err: true, nextTurn: 4,
			producer: peer{down: true}, other: peer{nextTurn: 5}},
		{name: "the producer is down, and the other peer has the block", current: 9,
			settled: true, err: true, nextTurn: 4, head: 3,
			producer: peer{down: true, blocks: []int32{3}}, other: peer{nextTurn: 4, synced: true}},
		{name: "the producer has no block, and the other peer is down", current: 9,
			settled: true, nextTurn: 4,
			producer: peer{nextTurn: 4}, other: peer{down: true}},
		{name: "the producer is behind, and the other peer is down", current: 9, err: true, nextTurn: 4,
			producer: peer{nextTurn: 1}, other: peer{down: true}},
		{name: "the producer may have lost its block, and the other peer is down", current: 9,
			err: true, nextTurn: 4,
			producer: peer{nextTurn: 4, starting: true}, other: peer{down: true}},
		{name: "the producer may have lost its block, and the other peer has none", current: 9,
			settled: true, nextTurn: 9,
			producer: peer{nextTurn: 4, starting: true}, other: peer{nextTurn: 4}},
		{name: "the producer has asked the others", current: 9, settled: true, nextTurn: 4,
			producer: peer{nextTurn: 5, starting: true}, other: peer{down: true}},
		{name: "the producer has the block", current: 9, settled: true, nextTurn: 4, head: 3,
			producer: peer{nextTurn: 3, producing: true, blocks: []int32{3}}, other: peer{down: true}},
		{name: "the producer has a block that does not fit", current: 3, nextTurn: 4,
			producer: peer{nextTurn: 4, blocks: []int32{0, 3}}, other: peer{nextTurn: 4}},
		{name: "the producer has a block that does not fit when its turn is over", current: 4,
			settled: true, nextTurn: 4,
			producer: peer{nextTurn: 4, blocks: []int32{0, 3}}, other: peer{nextTurn: 4}},
		{name: "the other peer is ahead", current: 9, settled: true, err: true, nextTurn: 8,
			producer: peer{down: true}, other: peer{nextTurn: 9}},
		{name: "the other peer is ahead and has a block", current: 9, settled: true, err: true, nextTurn: 6,
			producer: peer{down: true, blocks: []int32{6}}, other: peer{nextTurn: 9, synced: true}},
		{name: "all peers are behind", current: 9, settled: true, nextTurn: 9,
			producer: peer{nextTurn: 3}, other: peer{nextTurn: 1}},
		{name: "the other peer is not done with a later turn", current: 9, settled: true, nextTurn: 4,
			producer: peer{nextTurn: 1}, other: peer{nextTurn: 4, producing: true}},
	} {
		for _, v := range chains {
			v.chain.rt.period = period
			v.chain.rt.setHead(genesis)
		}
		for i, p := range []peer{test.producer, test.other} {
			v := chains[i]
			v.chain.rt.stopService(v.config.DatabaseID)
			if !p.absent {
				v.chain.rt.startService(v.chain)
			}
			v.chain.rt.peers = v.config.Peers
			for _, h := range p.blocks {
				user, err := newRandomNode(v.chain, true)
				if err != nil {
					t.Fatal(err)
				}
				if err = user.query(types.ReadQuery, []types.Query{buildQuery("SELECT 1")}, false); err != nil {
					t.Fatal(err)
				}
				at := v.chain.rt.chainInitTime.Add(time.Duration(h)*period + time.Minute)
				if err = v.chain.produceBlock(at); err != nil {
					t.Fatal(err)
				}
			}
			if p.synced {
				v.chain.rt.setHead(chains[0].chain.rt.getHead())
			}
			if p.down {
				v.chain.rt.peers = &proto.Peers{} // makes it refuse the call
			}
			v.chain.rt.SetNextTurn(p.nextTurn)
			v.chain.producing.Store(p.producing)
			v.chain.settled.Store(!p.starting)
		}
		c.rt.SetNextTurn(4)
		c.rt.updateTime(c.rt.chainInitTime.Add(time.Duration(test.current)*period + time.Minute))

		settled, err := c.settleTurn()
		if settled != test.settled || (err != nil) != test.err {
			t.Errorf("%s: settled = %v, err = %v", test.name, settled, err)
		}
		if next, head := c.rt.getNextTurn(), c.rt.getHead().Height; next != test.nextTurn || head != test.head {
			t.Errorf("%s: next turn = %d, head = %d", test.name, next, head)
		}
	}
}
