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
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
	"github.com/syndtr/goleveldb/leveldb"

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

func TestNewChainAfterFailedOpen(t *testing.T) {
	Convey("Given a chain and no open databases", t, func() {
		// All chains of a process share the databases, so set those of the other tests aside
		blk, tx := blkDB, txDB
		blkDB, txDB = nil, nil
		Reset(func() {
			for _, db := range []*leveldb.DB{blkDB, txDB} {
				if db != nil {
					_ = db.Close()
				}
			}
			blkDB, txDB = blk, tx
		})

		_, peers, err := createTestPeers(1)
		So(err, ShouldBeNil)
		genesis, err := createRandomBlock(genesisHash, true)
		So(err, ShouldBeNil)
		prefix := path.Join(testDataDir, t.Name())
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

		Convey("It should fail while one of them is locked and work after that", func() {
			for _, suffix := range []string{"-block-state.ldb", "-ack-req-resp.ldb"} {
				lock, err := leveldb.OpenFile(prefix+suffix, nil)
				So(err, ShouldBeNil)
				for i := 0; i < 2; i++ {
					_, err = NewChain(config)
					So(err, ShouldWrap, syscall.EAGAIN)
				}
				So(lock.Close(), ShouldBeNil)
			}
			chain, err := NewChain(config)
			So(err, ShouldBeNil)
			So(chain.Stop(), ShouldBeNil)
		})
	})
}

func TestCheckAndPushNewBlockSigner(t *testing.T) {
	_, peers, err := createTestPeers(2)
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	pk, err := kms.GetLocalPrivateKey()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	forger, _, err := asymmetric.GenSecp256k1KeyPair()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	parent := hash.THashH([]byte("parent"))
	c := &Chain{pk: pk, rt: &runtime{
		chainInitTime: time.Now().Add(-time.Minute),
		period:        time.Second,
		nextTurn:      2, // the turn of peers.Servers[1]
		head:          &state{Head: parent},
		peers:         peers,
		server:        peers.Servers[0],
	}}

	// Blocks signed by another key on behalf of this node and of the peer whose turn it is
	for _, producer := range peers.Servers {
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
	_, peers, err := createTestPeers(2)
	must(err)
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
	t.Cleanup(func() { _ = c.st.Close(false) })
	c.rt.SetNextTurn(2) // the turn of peers.Servers[1] just ended
	user, err := newRandomNode(c, true)
	must(err)

	request := func(qt types.QueryType, pattern string) *types.Request {
		req, err := user.buildQuery(qt, []types.Query{buildQuery(pattern)})
		must(err)
		return req
	}
	// newBlock returns a block that the producer built and signed, as a peer decodes it
	newBlock := func(writes ...*types.Request) *types.Block {
		block := &types.Block{SignedHeader: types.SignedHeader{Header: types.Header{
			Producer:   peers.Servers[1],
			ParentHash: *genesis.BlockHash(),
			Timestamp:  genesis.Timestamp().Add(testPeriod * 3 / 2),
		}}}
		for i, req := range writes {
			resp := &types.SignedResponseHeader{ResponseHeader: types.ResponseHeader{
				Request: req.Header.RequestHeader, RequestHash: req.Header.Hash(), LogOffset: uint64(i),
			}}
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
	// The producer signed this block, and another peer changed it
	changed := newBlock(create, insert, insert)
	changed.QueryTxs[1].Request.Payload.Queries[0].Pattern = "INSERT INTO t VALUES (2)"
	unsigned := request(types.WriteQuery, "INSERT INTO t VALUES (3)")
	unsigned.Header.Signature = nil
	otherDatabase := request(types.WriteQuery, "INSERT INTO t VALUES (4)")
	otherDatabase.Header.DatabaseID = testDatabaseID
	must(otherDatabase.Sign(user.PrivateKey))

	for _, test := range []struct {
		name  string
		block *types.Block
		err   error
	}{
		{"a changed write", changed, types.ErrMerkleRootVerification},
		{"an unsigned write", newBlock(create, insert, unsigned), verifier.ErrSignatureNotMatch},
		{"a write for another database", newBlock(create, insert, otherDatabase), types.ErrDatabaseNotMatch},
	} {
		if err = c.CheckAndPushNewBlock(test.block); !errors.Is(err, test.err) {
			t.Errorf("unexpected error for a block with %s: %v", test.name, err)
		}
		// Not even the valid writes before it may have been executed
		expectRows("SHOW TABLES", "[]")
	}

	// A client sent the same write twice
	if err = c.CheckAndPushNewBlock(newBlock(create, insert, insert)); err != nil {
		t.Errorf("unexpected error for a valid block: %v", err)
	}
	expectRows("SELECT v FROM t", "[{[1]} {[1]}]")
}

func TestProcessBlocksBillingError(t *testing.T) {
	// The head block has a request without a signee, which billing cannot charge
	block := &types.Block{QueryTxs: []*types.QueryAsTx{{
		Request:  &types.Request{},
		Response: &types.SignedResponseHeader{},
	}}}
	c := &Chain{
		heights:      make(chan int32),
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.processBlocks(ctx)
	}()
	// Height 1 is a billing height in the turn of this node
	c.heights <- 1
	cancel()
	<-done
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

func TestMultiChain(t *testing.T) {
	//log.SetLevel(log.InfoLevel)
	// Create genesis block
	genesis, err := createRandomBlock(genesisHash, true)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	// Create peer list: `testPeersNumber` miners + 1 block producer
	nis, peers, err := createTestPeers(testPeersNumber + 1)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	for i, p := range peers.Servers {
		t.Logf("peer #%d: %s", i, p)
	}

	// Create config info from created nodes
	bpinfo := &conf.BPInfo{
		PublicKey: testPubKey,
		NodeID:    peers.Servers[testPeersNumber],
		Nonce:     nis[testPeersNumber].Nonce,
	}
	knownnodes := make([]proto.Node, 0, testPeersNumber+1)

	for i, v := range peers.Servers {
		knownnodes = append(knownnodes, proto.Node{
			ID: v,
			Role: func() proto.ServerRole {
				if i < testPeersNumber {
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
	peers.Servers = peers.Servers[:testPeersNumber]

	// Create sql-chain instances
	chains := make([]*chainParams, testPeersNumber)

	for i := range chains {
		// Combine data file path
		dbfile := path.Join(testDataDir, fmt.Sprintf("%s-%02d", t.Name(), i))

		// Create new RPC server
		server := rpc.NewServer()

		if err = server.InitRPCServer("127.0.0.1:0", testPrivKeyFile, testMasterKey); err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		go server.Serve()
		defer server.Stop()

		// Create multiplexing service from RPC server
		mux, err := NewMuxService(route.SQLChainRPCName, server)

		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}

		// Create chain instance
		config := &Config{
			DatabaseID:      testDatabaseID,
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
		return
	}

	go bpsvr.Serve()
	defer bpsvr.Stop()

	// Create global config and initialize route table
	knownnodes[testPeersNumber].Addr = bpsvr.Listener.Addr().String()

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
		if err = v.chain.Start(); err != nil {
			t.Fatalf("error occurred: %v", err)
		}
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
	for i, v := range chains {
		cli, err := newRandomNode(v.chain, i == 0)
		if err != nil {
			t.Fatalf("error occurred: %v", err)
		}
		err = cli.sendQuery(req)
		if err != nil {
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
