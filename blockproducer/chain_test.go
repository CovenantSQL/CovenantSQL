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

package blockproducer

import (
	"context"
	"fmt"
	"os"
	"path"
	"sort"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	pi "github.com/CovenantSQL/CovenantSQL/blockproducer/interfaces"
	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	"github.com/CovenantSQL/CovenantSQL/proto"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
)

func newTransfer(
	nonce pi.AccountNonce, signer *asymmetric.PrivateKey,
	sender, receiver proto.AccountAddress, amount uint64,
) (
	t *types.Transfer, err error,
) {
	t = types.NewTransfer(&types.TransferHeader{
		Sender:   sender,
		Receiver: receiver,
		Nonce:    nonce,
		Amount:   amount,
	})
	err = t.Sign(signer)
	return
}

// changeFirstTransfer returns a copy of bl, decoded as a node that relays it decodes it, in which
// the amount of the first transfer is changed.
func changeFirstTransfer(bl *types.BPBlock) (*types.BPBlock, error) {
	enc, err := utils.EncodeMsgPack(bl)
	if err != nil {
		return nil, err
	}
	changed := &types.BPBlock{}
	if err = utils.DecodeMsgPack(enc.Bytes(), changed); err != nil {
		return nil, err
	}
	changed.Transactions[0].(*pi.TransactionWrapper).Unwrap().(*types.Transfer).Amount++
	return changed, nil
}

func newCreateDatabase(
	nonce pi.AccountNonce, signer *asymmetric.PrivateKey,
	owner proto.AccountAddress,
) (
	t *types.CreateDatabase, err error,
) {
	t = types.NewCreateDatabase(&types.CreateDatabaseHeader{
		Owner: owner,
		Nonce: nonce,
	})
	err = t.Sign(signer)
	return
}

func newProvideService(
	nonce pi.AccountNonce, signer *asymmetric.PrivateKey,
	contract proto.AccountAddress,
) (
	t *types.ProvideService, err error,
) {
	t = types.NewProvideService(&types.ProvideServiceHeader{
		Nonce: nonce,
	})
	err = t.Sign(signer)
	return
}

func TestChain(t *testing.T) {
	Convey("Given a new block producer chain", t, func() {
		var (
			rawids = [...]proto.RawNodeID{
				{Hash: hash.Hash{0x0, 0x0, 0x0, 0x1}},
				{Hash: hash.Hash{0x0, 0x0, 0x0, 0x2}},
				{Hash: hash.Hash{0x0, 0x0, 0x0, 0x3}},
				{Hash: hash.Hash{0x0, 0x0, 0x0, 0x4}},
				{Hash: hash.Hash{0x0, 0x0, 0x0, 0x5}},
			}

			err     error
			config  *Config
			genesis *types.BPBlock
			begin   time.Time
			leader  proto.NodeID
			servers []proto.NodeID
			chain   *Chain

			priv1, priv2 *asymmetric.PrivateKey
			addr1, addr2 proto.AccountAddress
			dbid1        = proto.DatabaseID("db#1")
		)

		priv1, err = kms.GetLocalPrivateKey()
		So(err, ShouldBeNil)
		priv2, _, err = asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		addr1, err = crypto.PubKeyHash(priv1.PubKey())
		So(err, ShouldBeNil)
		addr2, err = crypto.PubKeyHash(priv2.PubKey())

		genesis = &types.BPBlock{
			SignedHeader: types.BPSignedHeader{
				BPHeader: types.BPHeader{
					Timestamp: time.Now().Add(-10 * time.Second),
				},
			},
			Transactions: []pi.Transaction{
				types.NewBaseAccount(&types.Account{
					Address: addr1,
					TokenBalance: [5]uint64{
						1000000, 1000000, 1000000, 1000000, 1000000,
					},
				}),
			},
		}
		err = genesis.SetHash()
		So(err, ShouldBeNil)
		begin = genesis.Timestamp()

		for _, v := range rawids {
			servers = append(servers, v.ToNodeID())
		}
		leader = servers[0]

		config = &Config{
			Genesis:  genesis,
			DataFile: path.Join(testingDataDir, t.Name()),
			Server:   nil,
			Peers: &proto.Peers{
				PeersHeader: proto.PeersHeader{
					Leader:  leader,
					Servers: servers,
				},
			},
			NodeID: leader,
			Period: time.Duration(1 * time.Second),
			Tick:   time.Duration(300 * time.Millisecond),
		}

		Convey("A new chain running before genesis time should be waiting for genesis", func() {
			config.Genesis.SignedHeader.Timestamp = time.Now().Add(24 * time.Hour)
			err = genesis.SetHash()
			So(err, ShouldBeNil)
			chain, err = NewChain(config)
			So(err, ShouldBeNil)

			var sv = rpc.NewServer()
			err = sv.InitRPCServer("localhost:0", testingPrivateKeyFile, []byte{})
			So(err, ShouldBeNil)
			defer sv.Stop()
			chain.server = sv
			chain.confirms = 1
			chain.Start()
			defer func() {
				err = chain.Stop()
				So(err, ShouldBeNil)
				chain = nil
			}()
			time.Sleep(5 * chain.period)
			var _, count, height, err = chain.fetchLastIrreversibleBlock()
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 0)
			So(height, ShouldEqual, 0)
		})

		chain, err = NewChain(config)
		So(err, ShouldBeNil)
		So(chain, ShouldNotBeNil)

		// Close chain on reset
		Reset(func() {
			if chain != nil {
				err = chain.Stop()
				So(err, ShouldBeNil)
			}
			err = os.Remove(config.DataFile)
			So(err, ShouldBeNil)
		})

		Convey("When chain service are created over the chain instance", func() {
			var rpcService = &ChainRPCService{chain: chain}
			err = rpcService.QuerySQLChainProfile(
				&types.QuerySQLChainProfileReq{DBID: dbid1},
				&types.QuerySQLChainProfileResp{})
			So(err, ShouldNotBeNil)

			var fetchBlockResp = &types.FetchLastIrreversibleBlockResp{}
			err = rpcService.FetchLastIrreversibleBlock(
				&types.FetchLastIrreversibleBlockReq{Address: addr1}, fetchBlockResp)
			So(err, ShouldBeNil)
			So(fetchBlockResp.SQLChains, ShouldBeEmpty)

			var (
				queryBalanceReq  = &types.QueryAccountTokenBalanceReq{Addr: addr2, TokenType: 0}
				queryBalanceResp = &types.QueryAccountTokenBalanceResp{}
			)
			err = rpcService.QueryAccountTokenBalance(queryBalanceReq, queryBalanceResp)
			So(err, ShouldBeNil)
			So(queryBalanceResp.OK, ShouldBeFalse)

			Convey("Chain APIs should return correct result of state objects", func() {
				var loaded bool
				_, loaded = chain.immutable.loadOrStoreProviderObject(addr1, &types.ProviderProfile{})
				So(loaded, ShouldBeFalse)
				_, loaded = chain.immutable.loadOrStoreSQLChainObject(dbid1, &types.SQLChainProfile{
					ID:     dbid1,
					Miners: []*types.MinerInfo{{Address: addr2}},
					Users:  []*types.SQLChainUser{{Address: addr1, Permission: &types.UserPermission{Role: types.Admin}}},
				})
				So(loaded, ShouldBeFalse)
				_, loaded = chain.immutable.loadOrStoreAccountObject(addr2, &types.Account{
					Address:      addr2,
					TokenBalance: [types.SupportTokenNumber]uint64{100, 100, 100, 100, 100},
				})
				So(loaded, ShouldBeFalse)

				sps := chain.immutable.compileChanges(nil)
				_ = store(chain.storage, sps, nil)
				chain.immutable.commit()

				err = rpcService.QuerySQLChainProfile(
					&types.QuerySQLChainProfileReq{DBID: dbid1},
					&types.QuerySQLChainProfileResp{})
				So(err, ShouldBeNil)
				err = rpcService.FetchLastIrreversibleBlock(
					&types.FetchLastIrreversibleBlockReq{Address: addr2}, fetchBlockResp)
				So(err, ShouldBeNil)
				So(fetchBlockResp.SQLChains, ShouldNotBeEmpty)

				err = rpcService.QueryAccountTokenBalance(queryBalanceReq, queryBalanceResp)
				So(err, ShouldBeNil)
				So(queryBalanceResp.OK, ShouldBeTrue)
				So(queryBalanceResp.Balance, ShouldEqual, 100)

				// query for account sqlchain profiles
				var profilesResp = new(types.QueryAccountSQLChainProfilesResp)
				_ = rpcService.QueryAccountSQLChainProfiles(&types.QueryAccountSQLChainProfilesReq{Addr: addr1}, profilesResp)
				So(profilesResp.Profiles, ShouldNotBeEmpty)
				So(profilesResp.Profiles[0].ID, ShouldEqual, dbid1)

				// The nonce of addr2 is 0, so a block applying this unsigned transaction would
				// add its balance to addr2: neither AddTx nor a restart should put it into the
				// pool.
				var tx = types.NewBaseAccount(&types.Account{
					Address:      addr2,
					TokenBalance: [types.SupportTokenNumber]uint64{100, 100, 100, 100, 100},
				})
				chain.processAddTxReq(&types.AddTxReq{Tx: tx})
				So(chain.txPool, ShouldBeEmpty)
				err = store(chain.storage, []storageProcedure{addTx(tx)}, nil)
				So(err, ShouldBeNil)
				err = chain.Stop()
				So(err, ShouldBeNil)
				chain, err = NewChain(config)
				So(err, ShouldBeNil)
				So(chain.txPool, ShouldBeEmpty)
			})

			Convey("Chain APIs should return correct result of tx state", func() {
				var tx pi.Transaction
				tx, err = newTransfer(1, priv1, addr1, addr2, 1)
				So(err, ShouldBeNil)
				So(tx, ShouldNotBeNil)

				var (
					req  = &types.QueryTxStateReq{Hash: tx.Hash()}
					resp = &types.QueryTxStateResp{}
				)
				err = rpcService.QueryTxState(req, resp)
				So(err, ShouldBeNil)
				So(resp.State, ShouldEqual, pi.TransactionStateNotFound)

				chain.headBranch.addTx(tx)
				err = rpcService.QueryTxState(req, resp)
				So(err, ShouldBeNil)
				So(resp.State, ShouldEqual, pi.TransactionStatePending)

				delete(chain.headBranch.unpacked, req.Hash)
				chain.headBranch.packed[req.Hash] = tx
				err = rpcService.QueryTxState(req, resp)
				So(err, ShouldBeNil)
				So(resp.State, ShouldEqual, pi.TransactionStatePacked)

				delete(chain.headBranch.packed, req.Hash)
				_, err = chain.storage.Writer().Exec(`INSERT INTO "indexed_transactions" (
	"block_height",
	"tx_index",
	"hash",
	"block_hash",
	"timestamp",
	"tx_type",
	"address",
	"raw"
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
					1,
					0,
					tx.Hash().String(),
					"",
					tx.GetTimestamp().UnixNano(),
					tx.GetTransactionType(),
					tx.GetAccountAddress().String(),
					"",
				)
				So(err, ShouldBeNil)
				err = rpcService.QueryTxState(req, resp)
				So(err, ShouldBeNil)
				So(resp.State, ShouldEqual, pi.TransactionStateConfirmed)
			})

			Convey("QueryTxState sees a transaction right after AddTx returns", func() {
				chain.goFunc(chain.processTxs)
				for nonce := pi.AccountNonce(1); nonce <= 5; nonce++ {
					tx, err := newTransfer(nonce, priv1, addr1, addr2, 1)
					So(err, ShouldBeNil)
					err = rpcService.AddTx(&types.AddTxReq{Tx: tx}, &types.AddTxResp{})
					So(err, ShouldBeNil)
					resp := &types.QueryTxStateResp{}
					err = rpcService.QueryTxState(&types.QueryTxStateReq{Hash: tx.Hash()}, resp)
					So(err, ShouldBeNil)
					So(resp.State, ShouldEqual, pi.TransactionStatePending)
				}
			})

			Convey("AddTx returns why it refuses a transaction", func() {
				chain.goFunc(chain.processTxs)
				add := func(tx pi.Transaction) error {
					return rpcService.AddTx(&types.AddTxReq{Tx: tx}, &types.AddTxResp{})
				}
				tx, err := newTransfer(1, priv1, addr1, addr2, 1)
				So(err, ShouldBeNil)
				So(add(tx), ShouldBeNil)
				// Other block producers may have sent it before
				So(add(tx), ShouldBeNil)

				tx, err = newTransfer(1+conf.MaxPendingTxsPerAccount, priv1, addr1, addr2, 1)
				So(err, ShouldBeNil)
				So(add(tx), ShouldWrap, ErrInvalidAccountNonce)
				tx, err = newTransfer(2, priv1, addr1, addr2, 1)
				So(err, ShouldBeNil)
				tx.Amount++
				So(add(tx), ShouldWrap, verifier.ErrHashValueNotMatch)
				So(add(nil), ShouldEqual, ErrNilTx)
				So(chain.Stop(), ShouldBeNil)
				So(add(tx), ShouldEqual, context.Canceled)
				chain = nil
			})
		})

		Convey("The next nonce should follow the pending transactions that can be applied", func() {
			add := func(nonce pi.AccountNonce, amount uint64) {
				tx, err := newTransfer(nonce, priv1, addr1, addr2, amount)
				So(err, ShouldBeNil)
				So(chain.storeTx(tx), ShouldBeNil)
			}
			pending := func() (reasons []string) {
				for _, tx := range chain.headBranch.sortUnpackedTxs(nil) {
					resp := &types.QueryTxStateResp{}
					So((&ChainRPCService{chain: chain}).QueryTxState(
						&types.QueryTxStateReq{Hash: tx.Hash()}, resp), ShouldBeNil)
					So(resp.State, ShouldEqual, pi.TransactionStatePending)
					reasons = append(reasons, resp.Reason)
				}
				return
			}
			next := func() pi.AccountNonce {
				n, err := chain.nextNonce(addr1)
				So(err, ShouldBeNil)
				return n
			}
			add(1, 1)
			So(next(), ShouldEqual, 2)
			add(2, 1)
			So(next(), ShouldEqual, 3)
			// More than the balance, so another transaction can still take the nonce
			add(3, 2000000)
			So(next(), ShouldEqual, 3)
			So(pending(), ShouldResemble, []string{"", "", ErrInsufficientBalance.Error()})
			add(3, 1)
			So(next(), ShouldEqual, 4)
			sorted := chain.headBranch.sortUnpackedTxs(nil)
			for i := 0; i < 20; i++ {
				So(chain.headBranch.sortUnpackedTxs(nil), ShouldResemble, sorted)
			}

			So(chain.produceBlock(begin.Add(chain.period).UTC()), ShouldBeNil)
			So(next(), ShouldEqual, 4)
			balance, ok := chain.headBranch.preview.loadAccountTokenBalance(addr2, types.Particle)
			So(ok, ShouldBeTrue)
			So(balance, ShouldEqual, 3)
		})

		Convey("Multiple provide service", func() {
			var (
				nonce            pi.AccountNonce
				t1, t2           pi.Transaction
				loaded           bool
				po1, po2         *types.ProviderProfile
				bal1, bal2, bal3 uint64
			)

			// Create transaction for testing
			bal1, loaded = chain.headBranch.preview.loadAccountTokenBalance(addr1, types.Particle)
			So(loaded, ShouldBeTrue)
			nonce, err = chain.nextNonce(addr1)
			So(err, ShouldBeNil)
			So(nonce, ShouldEqual, 1)
			t1, err = newProvideService(nonce, priv1, addr1)
			So(err, ShouldBeNil)
			t2, err = newProvideService(nonce+1, priv1, addr1)
			So(err, ShouldBeNil)
			err = chain.storeTx(t1)
			So(err, ShouldBeNil)
			err = chain.produceBlock(begin.Add(chain.period * conf.BPHeightCIPFixProvideService).UTC())
			So(err, ShouldBeNil)
			bal2, loaded = chain.headBranch.preview.loadAccountTokenBalance(addr1, types.Particle)
			So(loaded, ShouldBeTrue)
			po1, loaded = chain.headBranch.preview.loadProviderObject(addr1)
			So(loaded, ShouldBeTrue)
			So(bal1-bal2, ShouldEqual, po1.Deposit)
			err = chain.storeTx(t2)
			So(err, ShouldBeNil)
			err = chain.produceBlock(begin.Add(chain.period * (conf.BPHeightCIPFixProvideService + 1)).UTC())
			So(err, ShouldBeNil)
			bal3, loaded = chain.headBranch.preview.loadAccountTokenBalance(addr1, types.Particle)
			So(bal3, ShouldEqual, bal2)
			po2, loaded = chain.headBranch.preview.loadProviderObject(addr1)
			So(po2, ShouldResemble, po1)
			So(po2 == po1, ShouldBeFalse)
		})

		Convey("When transfer transactions are added", func() {
			var (
				nonce          pi.AccountNonce
				t1, t2, t3, t4 pi.Transaction
				f0, f1         *branch
				bl, sibling    *types.BPBlock
			)

			// Create transactions for testing
			nonce, err = chain.nextNonce(addr1)
			So(err, ShouldBeNil)
			So(nonce, ShouldEqual, 1)
			t1, err = newTransfer(nonce, priv1, addr1, addr2, 1)
			So(err, ShouldBeNil)
			t2, err = newTransfer(nonce+1, priv1, addr1, addr2, 1)
			So(err, ShouldBeNil)
			t3, err = newCreateDatabase(nonce+2, priv1, addr1)
			So(err, ShouldBeNil)
			t4, err = newProvideService(nonce+3, priv1, addr1)
			So(err, ShouldBeNil)

			// Fork from #0
			f0 = chain.headBranch.makeArena()

			err = chain.storeTx(t1)
			So(err, ShouldBeNil)
			// A sibling block holding t1, produced before the chain packs t1
			var arena = f0.makeArena()
			arena.addTx(t1)
			_, sibling, err = arena.produceBlock(2, begin.Add(2*chain.period).UTC(), addr1, priv1)
			So(err, ShouldBeNil)
			Convey("The chain should report error on duplicated transaction", func() {
				err = chain.storeTx(t1)
				So(err, ShouldEqual, ErrExistedTx)
			})
			err = chain.produceBlock(begin.Add(chain.period).UTC())
			So(err, ShouldBeNil)

			// A sibling block that names the block producer address but is signed with another
			// key should be rejected
			_, bl, err = f0.produceBlock(2, begin.Add(2*chain.period).UTC(), addr1, priv2)
			So(err, ShouldBeNil)
			So(chain.pushBlock(bl), ShouldEqual, ErrInvalidBlockSigner)

			// So should a sibling block whose transfer was changed after it was signed, although
			// the pool holds a transfer with the hash that it carries
			bl, err = changeFirstTransfer(sibling)
			So(err, ShouldBeNil)
			So(chain.pushBlock(bl), ShouldWrap, types.ErrMerkleRootVerification)
			// A BP signature cannot make the changed transaction valid.
			So(bl.PackAndSignBlock(priv1), ShouldBeNil)
			So(chain.pushBlock(bl), ShouldWrap, verifier.ErrHashValueNotMatch)

			// Create a sibling block from fork#0 and apply
			_, bl, err = f0.produceBlock(2, begin.Add(2*chain.period).UTC(), addr1, priv1)
			So(err, ShouldBeNil)
			So(bl, ShouldNotBeNil)
			err = chain.pushBlock(bl)
			So(err, ShouldBeNil)

			// Fork from #1
			f1 = chain.headBranch.makeArena()

			err = chain.storeTx(t2)
			So(err, ShouldBeNil)

			// And a block on the head whose transfer was changed after it was signed
			_, bl, err = chain.headBranch.makeArena().produceBlock(
				2, begin.Add(2*chain.period).UTC(), addr1, priv1)
			So(err, ShouldBeNil)
			bl, err = changeFirstTransfer(bl)
			So(err, ShouldBeNil)
			So(chain.pushBlock(bl), ShouldWrap, types.ErrMerkleRootVerification)
			So(bl.PackAndSignBlock(priv1), ShouldBeNil)
			So(chain.pushBlock(bl), ShouldWrap, verifier.ErrHashValueNotMatch)

			err = chain.produceBlock(begin.Add(2 * chain.period).UTC())
			So(err, ShouldBeNil)

			err = chain.storeTx(t3)
			So(err, ShouldBeNil)
			err = chain.storeTx(t4)
			So(err, ShouldBeNil)
			err = chain.produceBlock(begin.Add(3 * chain.period).UTC())
			So(err, ShouldBeNil)
			// Create a sibling block from fork#1 and apply
			f1, bl, err = f1.produceBlock(3, begin.Add(3*chain.period).UTC(), addr1, priv1)
			So(err, ShouldBeNil)
			So(bl, ShouldNotBeNil)
			f1.preview.commit()
			err = chain.pushBlock(bl)
			So(err, ShouldBeNil)

			// This should trigger a branch pruning on fork #0
			for i := uint32(4); i <= 6; i++ {
				err = chain.produceBlock(begin.Add(time.Duration(i) * chain.period).UTC())
				So(err, ShouldBeNil)
				// Create a sibling block from fork#1 and apply
				f1, bl, err = f1.produceBlock(
					i, begin.Add(time.Duration(i)*chain.period).UTC(), addr1, priv1)
				So(err, ShouldBeNil)
				So(bl, ShouldNotBeNil)
				f1.preview.commit()
				err = chain.pushBlock(bl)
				So(err, ShouldBeNil)

				Convey(fmt.Sprintf("Bug regression: duplicate branch #%d", i), func() {
					var branchCount = len(chain.branches)
					err = chain.pushBlock(bl)
					So(err, ShouldBeNil)
					So(branchCount, ShouldEqual, len(chain.branches))
				})
			}

			Convey("The chain immutable should be updated to irreversible block", func() {
				// Add more blocks to trigger immutable updating
				for i := uint32(7); i <= 12; i++ {
					err = chain.produceBlock(begin.Add(time.Duration(i) * chain.period).UTC())
					So(err, ShouldBeNil)
				}
				Convey("The chain should have same state after reloading", func() {
					err = chain.Stop()
					So(err, ShouldBeNil)
					chain, err = NewChain(config)
					So(err, ShouldBeNil)
					So(chain, ShouldNotBeNil)
					chain.stat()
				})
				Convey("The irreversible blocks should stay after adding block producers", func() {
					confirms, count := chain.confirms, chain.lastIrre.count
					err = chain.Stop()
					So(err, ShouldBeNil)
					for i := byte(6); i <= 9; i++ {
						id := proto.RawNodeID{Hash: hash.Hash{0x0, 0x0, 0x0, i}}
						config.Peers.Servers = append(config.Peers.Servers, id.ToNodeID())
					}
					chain, err = NewChain(config)
					So(err, ShouldBeNil)
					So(chain.confirms, ShouldEqual, confirms+2)
					for i := uint32(13); i <= 15; i++ {
						err = chain.produceBlock(begin.Add(time.Duration(i) * chain.period).UTC())
						So(err, ShouldBeNil)
						So(chain.lastIrre.count, ShouldBeGreaterThanOrEqualTo, count)
					}
					So(chain.lastIrre.count, ShouldEqual, count+1)
				})
			})

			Convey("The index should follow a switch of the head branch", func() {
				// Only fork #1 holds this transaction. It takes two blocks to become the head.
				t5, err := newTransfer(nonce+2, priv1, addr1, addr2, 1)
				So(err, ShouldBeNil)
				head := chain.headBranch.head
				So(len(chain.branches), ShouldEqual, 2)
				for i := uint32(8); i <= 9; i++ {
					fork := chain.branches[1-chain.headIndex].makeArena()
					fork.addTx(t5)
					_, bl, err = fork.produceBlock(
						i, begin.Add(time.Duration(i)*chain.period).UTC(), addr1, priv1)
					So(err, ShouldBeNil)
					So(chain.pushBlock(bl), ShouldBeNil)
				}
				So(chain.headBranch.head.hasAncestor(head), ShouldBeFalse)

				var indexed, expected []string
				rows, err := chain.storage.Reader().Query(`SELECT "hash" FROM "indexed_blocks"
	UNION ALL SELECT "block_hash" || "hash" FROM "indexed_transactions"`)
				So(err, ShouldBeNil)
				defer rows.Close()
				for rows.Next() {
					var v string
					So(rows.Scan(&v), ShouldBeNil)
					indexed = append(indexed, v)
				}
				So(rows.Err(), ShouldBeNil)
				for _, n := range chain.headBranch.head.fetchNodeList(1) {
					expected = append(expected, n.hash.String())
					block, _, err := chain.fetchBlockByCount(n.count)
					So(err, ShouldBeNil)
					for _, tx := range block.Transactions {
						expected = append(expected, n.hash.String()+tx.Hash().String())
					}
				}
				sort.Strings(indexed)
				sort.Strings(expected)
				So(indexed, ShouldResemble, expected)

				for i := uint32(10); i < 20; i++ {
					err = chain.produceBlock(begin.Add(time.Duration(i) * chain.period).UTC())
					So(err, ShouldBeNil)
				}
				state, err := chain.queryTxState(t5.Hash())
				So(err, ShouldBeNil)
				So(state, ShouldEqual, pi.TransactionStateConfirmed)
			})

			Convey("The chain head should switch to fork #1 if it grows to count 7", func() {
				// Add 2 more blocks to fork #1, this should trigger a branch switch to fork #1
				chain.stat()
				f1.addTx(t2)
				f1.addTx(t3)
				f1.addTx(t4)
				f1, bl, err = f1.produceBlock(7, begin.Add(8*chain.period).UTC(), addr1, priv1)
				So(err, ShouldBeNil)
				So(bl, ShouldNotBeNil)
				f1.preview.commit()
				err = chain.pushBlock(bl)
				So(err, ShouldBeNil)
				f1, bl, err = f1.produceBlock(8, begin.Add(9*chain.period).UTC(), addr1, priv1)
				So(err, ShouldBeNil)
				So(bl, ShouldNotBeNil)
				f1.preview.commit()
				err = chain.pushBlock(bl)
				So(err, ShouldBeNil)

				Convey("The chain should have same state after reloading", func() {
					err = chain.Stop()
					So(err, ShouldBeNil)
					chain, err = NewChain(config)
					So(err, ShouldBeNil)
					So(chain, ShouldNotBeNil)
					chain.stat()
				})

				Convey("The chain should report error if genesis in config is cleared", func() {
					err = chain.Stop()
					So(err, ShouldBeNil)
					config.Genesis = nil
					chain, err = NewChain(config)
					So(err, ShouldEqual, ErrNilGenesis)
					So(chain, ShouldBeNil)
				})

				Convey("The chain should report error if config is changed", func() {
					err = chain.Stop()
					So(err, ShouldBeNil)
					config.Genesis.Transactions = append(
						config.Genesis.Transactions,
						types.NewBaseAccount(&types.Account{
							Address:      addr2,
							TokenBalance: [5]uint64{1000, 1000, 1000, 1000, 1000},
						}),
					)
					chain, err = NewChain(config)
					So(err, ShouldWrap, types.ErrMerkleRootVerification)
					So(chain, ShouldBeNil)
				})

				Convey("The chain should report error if config is changed and rehashed", func() {
					err = chain.Stop()
					So(err, ShouldBeNil)
					config.Genesis.Transactions = append(
						config.Genesis.Transactions,
						types.NewBaseAccount(&types.Account{
							Address:      addr2,
							TokenBalance: [5]uint64{1000, 1000, 1000, 1000, 1000},
						}),
					)
					err = config.Genesis.SetHash()
					So(err, ShouldBeNil)
					chain, err = NewChain(config)
					So(err, ShouldEqual, ErrGenesisHashNotMatch)
					So(chain, ShouldBeNil)
				})

				Convey("The chain APIs should return expected results", func() {
					var (
						bl            *types.BPBlock
						count, height uint32
					)

					bl, _, err = chain.fetchBlockByHeight(100)
					So(bl, ShouldBeNil)
					So(err, ShouldBeNil)

					bl, _, err = chain.fetchBlockByCount(100)
					So(bl, ShouldBeNil)
					So(err, ShouldBeNil)

					bl, count, err = chain.fetchBlockByHeight(0)
					So(err, ShouldBeNil)
					So(count, ShouldEqual, 0)
					So(bl.BlockHash(), ShouldResemble, genesis.BlockHash())

					bl, height, err = chain.fetchBlockByCount(0)
					So(err, ShouldBeNil)
					So(height, ShouldEqual, 0)
					So(bl.BlockHash(), ShouldResemble, genesis.BlockHash())

					bl, count, height, err = chain.fetchLastIrreversibleBlock()
					So(err, ShouldBeNil)
					So(count, ShouldEqual, chain.lastIrre.count)
					So(height, ShouldEqual, chain.lastIrre.height)
					So(bl, ShouldResemble, chain.lastIrre.load())

					// Try to use the no-cache version
					var node = chain.headBranch.head.ancestorByCount(5)
					node.clear()
					bl, count, err = chain.fetchBlockByHeight(node.height)
					So(err, ShouldBeNil)
					So(count, ShouldEqual, node.count)
					So(bl.BlockHash(), ShouldResemble, &node.hash)
					bl, height, err = chain.fetchBlockByCount(node.count)
					So(err, ShouldBeNil)
					So(height, ShouldEqual, node.height)
					So(bl.BlockHash(), ShouldResemble, &node.hash)

					var irreBlock = chain.lastIrre.load()
					node.clear()
					bl, count, height, err = chain.fetchLastIrreversibleBlock()
					So(err, ShouldBeNil)
					So(bl, ShouldResemble, irreBlock)
				})

				Convey("Test run chain", func() {
					var sv = rpc.NewServer()
					err = sv.InitRPCServer("localhost:0", testingPrivateKeyFile, []byte{})
					So(err, ShouldBeNil)
					defer sv.Stop()

					chain.server = sv
					chain.confirms = 1
					chain.Start()
					defer func() {
						err = chain.Stop()
						So(err, ShouldBeNil)
						chain = nil
					}()
					chain.addTx(&types.AddTxReq{TTL: 1, Tx: t1})
					chain.addTx(&types.AddTxReq{TTL: 1, Tx: t2})
					chain.addTx(&types.AddTxReq{TTL: 1, Tx: t3})
					chain.addTx(&types.AddTxReq{TTL: 1, Tx: t4})
					time.Sleep(15 * chain.period)
				})
			})
		})
	})
}

func TestOpenStorage(t *testing.T) {
	Convey("A storage that cannot be opened should be an error", t, func() {
		_, err := openStorage("file:" + path.Join(t.TempDir(), "missing", "db"))
		So(err, ShouldNotBeNil)
	})
}
