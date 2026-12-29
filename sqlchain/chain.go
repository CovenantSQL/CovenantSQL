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
	"encoding/binary"
	"errors"
	"expvar"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
	mw "github.com/zserge/metric"

	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
	x "github.com/CovenantSQL/CovenantSQL/xenomint"
	xi "github.com/CovenantSQL/CovenantSQL/xenomint/interfaces"
	xs "github.com/CovenantSQL/CovenantSQL/xenomint/sqlite"
)

const (
	mwMinerChain               = "service:miner:chain"
	mwMinerChainBlockCount     = "head:count"
	mwMinerChainBlockHeight    = "head:height"
	mwMinerChainBlockHash      = "head:hash"
	mwMinerChainBlockTimestamp = "head:timestamp"
	mwMinerChainRequestsCount  = "requests:count"
)

var (
	metaBlockIndex = [4]byte{'B', 'L', 'C', 'K'}
	metaWriteIndex = [4]byte{'W', 'R', 'T', 'E'}

	leveldbConf = opt.Options{
		Compression: opt.SnappyCompression,
		// If the disk is full, such a transaction never gives back the lock that all writes need
		DisableLargeBatchTransaction: true,
	}
	// leveldbLock is held to open blkDB, to write it (RLock), and to write it alone
	leveldbLock sync.RWMutex
	blkDB       *leveldb.DB

	chainVars = expvar.NewMap(mwMinerChain)
)

// Chain represents a sql-chain.
type Chain struct {
	bi *blockIndex
	ai *ackIndex
	st *x.State
	cl *rpc.Caller
	rt *runtime

	// producing tells whether this node is making the block of its next turn right now
	producing atomic.Bool
	// settled is set once this node has settled all turns that have begun
	settled atomic.Bool
	// caughtUp is set once settled is and, on the leader, all of its writes are there and executed
	caughtUp atomic.Bool
	// billMutex is held while a billing is made
	billMutex sync.Mutex

	responses chan *types.ResponseHeader
	acks      chan *types.AckHeader

	// DBAccount info
	databaseID   proto.DatabaseID
	tokenType    types.TokenType
	gasPrice     uint64
	updatePeriod uint64

	// Cached fileds, may need to renew some of this fields later.
	//
	// pk is the private key of the local miner.
	pk *asymmetric.PrivateKey
	// addr is the AccountAddress generate from public key.
	addr *proto.AccountAddress
	// key prefixes of the blocks, and of the writes of this node that are in none
	metaBlockIndex []byte
	metaWriteIndex []byte

	// isLeader tells whether this node is the one that accepts writes from clients
	isLeader bool
	// nextOffset is the offset of the first write that is in no block
	nextOffset uint64

	// Atomic counters for stats
	cachedBlockCount int32

	// Metric vars to collect
	expVars *expvar.Map
}

// NewChain creates a new sql-chain struct.
func NewChain(c *Config) (chain *Chain, err error) {
	return NewChainWithContext(context.Background(), c)
}

// NewChainWithContext creates a new sql-chain struct with context.
func NewChainWithContext(ctx context.Context, c *Config) (chain *Chain, err error) {
	le := log.WithField("db", c.DatabaseID)

	// Open LevelDB for the blocks of all chains, unless it is open already
	blkFile := c.ChainFilePrefix + "-block-state.ldb"
	leveldbLock.Lock()
	if blkDB == nil {
		blkDB, err = leveldb.OpenFile(blkFile, &leveldbConf)
	}
	leveldbLock.Unlock()
	if err != nil {
		err = fmt.Errorf("open leveldb %s: %w", blkFile, err)
		return
	}

	// Cache local private key
	var (
		pk   *asymmetric.PrivateKey
		addr proto.AccountAddress
	)
	if pk, err = kms.GetLocalPrivateKey(); err != nil {
		err = fmt.Errorf("failed to cache private key: %w", err)
		return
	}
	addr, err = crypto.PubKeyHash(pk.PubKey())
	if err != nil {
		err = fmt.Errorf("failed to generate address: %w", err)
		return
	}

	metaKeyPrefix, err := c.DatabaseID.AccountAddress()
	if err != nil {
		err = fmt.Errorf("failed to generate database meta prefix: %w", err)
		return
	}

	// Open storage
	var strg xi.Storage
	if strg, err = xs.NewSqlite(c.DataFile); err != nil {
		err = fmt.Errorf("open data file of database %s: %w", c.DatabaseID, err)
		return
	}

	// Create chain state
	chain = &Chain{
		bi:           newBlockIndex(),
		ai:           newAckIndex(),
		cl:           rpc.NewCaller(),
		rt:           newRunTime(ctx, c),
		responses:    make(chan *types.ResponseHeader),
		acks:         make(chan *types.AckHeader),
		tokenType:    c.TokenType,
		gasPrice:     c.GasPrice,
		updatePeriod: c.UpdatePeriod,
		databaseID:   c.DatabaseID,

		pk:             pk,
		addr:           &addr,
		metaBlockIndex: utils.ConcatAll(metaKeyPrefix[:], metaBlockIndex[:]),
		metaWriteIndex: utils.ConcatAll(metaKeyPrefix[:], metaWriteIndex[:]),
		isLeader:       c.Peers.Leader == c.Server,

		expVars: new(expvar.Map).Init(),
	}
	var keep func(*types.Request, *types.Response) (func() error, error)
	if chain.isLeader {
		keep = chain.keepWrite
	}
	st := x.NewState(c.Server, strg, keep)
	chain.st = st
	defer func() {
		if err != nil {
			_ = st.Close()
			chain = nil
		}
	}()

	chain.expVars.Set(mwMinerChainBlockCount, new(expvar.Int))
	chain.expVars.Set(mwMinerChainBlockHeight, new(expvar.Int))
	chain.expVars.Set(mwMinerChainBlockHash, new(expvar.String))
	chain.expVars.Set(mwMinerChainBlockTimestamp, new(expvar.String))
	chain.expVars.Set(mwMinerChainRequestsCount, mw.NewCounter("5m1m"))

	chainVars.Set(string(c.DatabaseID), chain.expVars)

	le = le.WithField("peer", chain.rt.getPeerInfoString())

	// Read blocks and rebuild memory index
	var (
		last, parent *blockNode
		blockIter    = blkDB.NewIterator(util.BytesPrefix(chain.metaBlockIndex), nil)
	)
	defer blockIter.Release()
	for blockIter.Next() {
		var (
			k     = blockIter.Key()
			v     = blockIter.Value()
			block = &types.Block{}
		)

		if err = utils.DecodeMsgPack(v, block); err != nil {
			err = fmt.Errorf("decoding failed with key %x: %w", k, err)
			return
		}
		le.WithField("block", block.BlockHash().String()).Debug("loading block from database")

		if last == nil {
			if err = block.VerifyAsGenesis(); err != nil {
				err = fmt.Errorf("genesis verification failed: %w", err)
				return
			}
			// Set constant fields from genesis block
			chain.rt.setGenesis(block)
		} else if block.ParentHash().IsEqual(&last.hash) {
			if err = block.Verify(); err != nil {
				err = fmt.Errorf("block verification failed with key %x: %w", k, err)
				return
			}
			parent = last
		} else {
			if parent = chain.bi.lookupNode(block.ParentHash()); parent == nil {
				err = ErrParentNotFound
				return
			}
		}

		chain.updateNextOffset(block)
		// After a power failure, the state may lack the writes of the last blocks
		if chain.nextOffset > strg.Seq() {
			if err = st.ReplayBlock(block); err != nil {
				err = fmt.Errorf("replay stored block %s: %w", block.BlockHash(), err)
				return
			}
		}

		// do not cache block in memory in reloading
		last = newBlockNodeEx(
			chain.rt.getHeightFromTime(block.Timestamp()), block.BlockHash(), nil, parent)
		chain.bi.addBlock(last)
	}
	if err = blockIter.Error(); err != nil {
		err = fmt.Errorf("accumulated error of iterator: %w", err)
		return
	}

	// Execute the writes that a kill has kept from the state, or that it has lost in a power failure. If
	// LevelDB has lost one of them as well, those after it wait until Kayak or a block brings it.
	writes, err := chain.keptWrites(math.MaxUint64)
	if err != nil {
		return
	}
	for _, w := range writes {
		offset := w.Response.LogOffset
		if offset < st.Seq() {
			continue
		}
		if _, err = st.WriteAt(w.Request, offset, false); err != nil {
			err = fmt.Errorf("execute kept write %d: %w", offset, err)
			return
		}
	}

	// Initiate chain Genesis if block list is empty
	if last == nil {
		err = chain.genesis(c.Genesis)
		return
	}

	// Set chain state
	var head = &state{
		node:   last,
		Head:   last.hash,
		Height: last.height,
	}
	chain.rt.setHead(head)
	chain.rt.SetNextTurn(head.Height + 1)
	chain.ai.advance(chain.rt.getMinValidHeight())

	// update metric
	chain.updateMetrics()

	return
}

func (c *Chain) genesis(b *types.Block) (err error) {
	if b == nil {
		err = errors.New("genesis block not provided")
		return
	}
	if err = b.VerifyAsGenesis(); err != nil {
		err = fmt.Errorf("initialize chain state: %w", err)
		return
	}
	return c.pushBlock(b)
}

func (c *Chain) writeKey(offset uint64) []byte {
	return binary.BigEndian.AppendUint64(bytes.Clone(c.metaWriteIndex), offset)
}

// keepWrite stores a write that this node has accepted from a client. It stays there until pushBlock
// stores a block of this node that has it, or until drop removes it.
func (c *Chain) keepWrite(req *types.Request, resp *types.Response) (drop func() error, err error) {
	if err = c.completeResponse(resp); err != nil {
		return
	}
	var enc *bytes.Buffer
	if enc, err = utils.EncodeMsgPack(&types.QueryAsTx{Request: req, Response: &resp.Header}); err != nil {
		return
	}
	key := c.writeKey(resp.Header.LogOffset)
	drop = func() (err error) {
		leveldbLock.Lock() // no chain may write between a failed Sync and SetReadOnly
		defer leveldbLock.Unlock()
		// Without Sync, a power failure could bring it back instead of the next write with this offset
		if err = blkDB.Delete(key, &opt.WriteOptions{Sync: true}); err != nil {
			// The journal may have the removal, but LevelDB gives its sequence number to the next write too,
			// and then skips that one at the next start
			err = errors.Join(err, blkDB.SetReadOnly())
		}
		return
	}
	err = store(&leveldb.Batch{}, key, enc.Bytes())
	return
}

// store writes batch and value at key. LevelDB may need a new file after it has stored them. If it cannot
// create that one, it returns an error, which must not count, because the next start finds what is stored.
func store(batch *leveldb.Batch, key, value []byte) (err error) {
	batch.Put(key, value)
	leveldbLock.RLock()
	defer leveldbLock.RUnlock()
	if err = blkDB.Write(batch, nil); err != nil {
		if stored, getErr := blkDB.Get(key, nil); getErr == nil && bytes.Equal(stored, value) {
			log.WithError(err).Warning("stored, but the next write may fail")
			err = nil
		}
	}
	return
}

// keptWrites returns the kept writes below the offset end. Only those below the sequence of the state
// are committed.
func (c *Chain) keptWrites(end uint64) (writes []*types.QueryAsTx, err error) {
	iter := blkDB.NewIterator(&util.Range{Start: c.metaWriteIndex, Limit: c.writeKey(end)}, nil)
	defer iter.Release()
	for iter.Next() {
		w := &types.QueryAsTx{}
		if err = utils.DecodeMsgPack(iter.Value(), w); err != nil {
			return
		}
		writes = append(writes, w)
	}
	err = iter.Error()
	return
}

// writesForBlock returns the writes that the next block of this node has. It fails if the node has executed
// one that it no longer has, because LevelDB has lost it in a power failure, or if it lacks one before others.
func (c *Chain) writesForBlock() (writes []*types.QueryAsTx, err error) {
	if !c.isLeader {
		return // it keeps none
	}
	next, seq, end := c.nextOffset, c.st.Seq(), c.st.End() // in this order, because writes go on
	if writes, err = c.keptWrites(end); err != nil {
		return
	}
	for _, w := range writes {
		if w.Response.LogOffset == next {
			next += uint64(len(w.Request.Payload.Queries))
		}
	}
	switch {
	case next < seq:
		err = fmt.Errorf("the write at offset %d is lost and in no block, the next one gets %d. Stop the miner, "+
			"move the storage.db3 files of the database away, but keep them, because they may have the only copy of "+
			"the write, and start the miner again: it builds the database from the blocks and the Kayak logs. If it "+
			"then logs a next offset below %d, the Kayak logs lack writes too. Followers that have those skip the new "+
			"ones with their offsets, so their data differ from then on", next, end, end)
	case next < end:
		err = fmt.Errorf("the write at offset %d is lost, but this node has a later one. Another miner can still have "+
			"it in a block that this node has made: start the miner again when it can reach all others. If none has "+
			"the write, the database cannot go on", next)
	}
	return
}

func (c *Chain) updateNextOffset(b *types.Block) {
	if next, ok := b.CalcNextID(); ok && next > c.nextOffset {
		c.nextOffset = next
	}
}

// pushBlock pushes the signed block header to extend the current main chain.
func (c *Chain) pushBlock(b *types.Block) (err error) {
	// Prepare and encode
	var (
		h    = c.rt.getHeightFromTime(b.Timestamp())
		node = newBlockNode(h, b, c.rt.getHead().node)
		head = &state{
			node:   node,
			Head:   node.hash,
			Height: node.height,
		}

		blockKey = utils.ConcatAll(c.metaBlockIndex, node.indexKey())
		encBlock *bytes.Buffer
	)
	if encBlock, err = utils.EncodeMsgPack(b); err != nil {
		return
	}

	// Put block, which takes the place of the kept writes that it has
	batch := &leveldb.Batch{}
	if b.Producer() == c.rt.getServer() {
		for _, q := range b.QueryTxs {
			if q.Request.Header.QueryType == types.WriteQuery {
				batch.Delete(c.writeKey(q.Response.LogOffset))
			}
		}
	}
	if err = store(batch, blockKey, encBlock.Bytes()); err != nil {
		err = fmt.Errorf("put %s: %w", string(node.indexKey()), err)
		return
	}
	atomic.AddInt32(&c.cachedBlockCount, 1)
	c.updateNextOffset(b)
	c.rt.setHead(head)
	c.bi.addBlock(node)

	// update metrics
	c.updateMetrics()

	// Keep track of the queries from the new block
	var (
		ierr error
		le   = log.WithFields(log.Fields{
			"db":         c.databaseID,
			"producer":   b.Producer(),
			"block_hash": b.BlockHash(),
		})
	)
	for i, v := range b.QueryTxs {
		if ierr = c.AddResponse(v.Response); ierr != nil {
			le.WithFields(log.Fields{
				"index": i,
			}).WithError(ierr).Warn("failed to add Response to ackIndex")
		}
	}
	for i, v := range b.Acks {
		if ierr = c.remove(v); ierr != nil {
			le.WithFields(log.Fields{
				"index": i,
			}).WithError(ierr).Warn("failed to remove Ack from ackIndex")
		}
	}

	c.logEntry().WithFields(log.Fields{
		"block":      b.BlockHash().String()[:8],
		"producer":   b.Producer()[:8],
		"queryCount": len(b.QueryTxs),
		"ackCount":   len(b.Acks),
		"blockTime":  b.Timestamp().Format(time.RFC3339Nano),
		"height":     c.rt.getHeightFromTime(b.Timestamp()),
		"head": fmt.Sprintf("%s <- %s",
			func() string {
				if head.node.parent != nil {
					return head.node.parent.hash.String()[:8]
				}
				return "|"
			}(), head.Head.String()[:8]),
		"headHeight": c.rt.getHead().Height,
	}).Info("pushed new block")
	return
}

// produceBlock prepares, signs and pushes the pending block, which the other peers fetch.
func (c *Chain) produceBlock(now time.Time) (err error) {
	writes, err := c.writesForBlock()
	if err != nil {
		return
	}
	frs, reads := c.st.CommitEx()
	if len(frs) == 0 && len(writes) == 0 && len(reads) == 0 {
		c.logEntryWithHeadState().Debug("no query found in current period, skip block producing")
		return
	}
	var block = &types.Block{
		SignedHeader: types.SignedHeader{
			Header: types.Header{
				Version:     0x01000000,
				Producer:    c.rt.getServer(),
				GenesisHash: c.rt.genesisHash,
				ParentHash:  c.rt.getHead().Head,
				// MerkleRoot: will be set by BPBlock.PackAndSignBlock(PrivateKey)
				Timestamp: now,
			},
		},
		FailedReqs: frs,
		QueryTxs:   append(make([]*types.QueryAsTx, 0, len(writes)+len(reads)), writes...),
		Acks:       c.ai.acks(c.rt.getHeightFromTime(now)),
	}
	for _, v := range reads {
		// TODO(leventeliu): maybe block waiting at a ready channel instead?
		for !v.Ready() {
			time.Sleep(c.rt.period / 10)
			if c.rt.ctx.Err() != nil {
				err = c.rt.ctx.Err()
				return
			}
		}
		block.QueryTxs = append(block.QueryTxs, &types.QueryAsTx{
			// TODO(leventeliu): add acks for billing.
			Request:  v.Req,
			Response: &v.Resp.Header,
		})
	}
	// Sign block
	if err = block.PackAndSignBlock(c.pk); err != nil {
		return
	}
	return c.pushBlock(block)
}

// settleTurn finds out what came of the last turn. It is settled if this node has its block, if there
// is none, or if this node refuses the block and all other peers have answered or one of them has
// settled it. A refusal only counts once the turn is over, unless this node is the producer. The next
// turn must not start before: its block would not extend a block that is only late, and the chain would
// fork. For the same reason, a block that this node failed to add is not refused, but fetched again.
//
// "None" is final only once the turn is over, so catchUp asks again before it runs the next turn. This
// does not rely on a producer that has said so to make no block in the rest of its turn.
//
// The answer of the producer is enough. The others are asked if it cannot say, or if it is this node.
// An error tells that a peer did not answer, also if another one could settle the turn, or that this
// node failed to add the block.
func (c *Chain) settleTurn() (settled bool, err error) {
	var (
		next    = c.rt.getNextTurn()
		h       = next - 1
		current = c.rt.getHeightFromTime(c.rt.now())
		servers = c.rt.getPeers().Servers
		le      = c.logEntryWithHeadState()

		passed    int32 // lowest next turn of the peers that have settled h without a block
		producing bool
	)
	if c.rt.getHead().Height >= h {
		return true, nil
	}
	for i := range servers {
		// The producer of h comes first
		server := servers[(int(h)+i)%len(servers)]
		if server == c.rt.getServer() {
			continue
		}
		if c.rt.ctx.Err() != nil {
			return false, err // a call would dial before it looks at the context
		}
		req := &MuxFetchBlockReq{DatabaseID: c.databaseID, FetchBlockReq: FetchBlockReq{Height: h}}
		resp := &MuxFetchBlockResp{}
		// There is no time limit, because a block that needs longer would never arrive. The call
		// ends with the session, which does not outlive a peer that is gone.
		if cerr := c.cl.CallNodeWithContext(
			c.rt.ctx, server, route.SQLCFetchBlock.String(), req, resp); cerr != nil {
			// This includes a peer that does not know the chain: it may be starting or stopping, or have
			// failed to load the chain, and still have the only copy of the block
			err = fmt.Errorf("fetch block %d from %s: %w", h, server, cerr)
			continue
		}
		if resp.Block != nil {
			cerr := c.CheckAndPushNewBlock(resp.Block)
			if cerr == nil {
				return true, err
			}
			if errors.Is(cerr, ErrBlockNotAdded) {
				return false, cerr
			}
			le.WithError(cerr).Error("failed to check and push new block")
			// This node goes on without the block if the other peers allow it
			resp.FetchBlockResp = FetchBlockResp{}
		}
		if i == 0 {
			if resp.NextTurn > h {
				return true, nil // the producer did not make a block
			}
			if resp.Producing || current <= h {
				return false, nil // it still can
			}
		}
		if resp.NextTurn > next && (passed == 0 || passed > resp.NextTurn) {
			passed = resp.NextTurn
		}
		producing = producing || resp.Producing
	}
	switch {
	case passed > 0:
		// There is no block before passed-1 either
		next = max(next, min(passed-1, current))
	case err != nil:
		return false, err
	case !producing:
		// No peer has a block from h on that this node takes, and none begins in a turn that is over:
		// a producer does not begin in the last tick of its turn, and the clocks of the peers have to
		// agree to less than a tick
		next = max(next, current)
	}
	c.rt.SetNextTurn(next)
	return true, err
}

// runCurrentTurn does the check and runs block producing if its my turn. It does nothing if the turn
// has not begun, because the time that it reads becomes the time of the block.
func (c *Chain) runCurrentTurn() {
	h := c.rt.getNextTurn()
	// In the turn in which it starts, this node may have made a block before and lost it with its data.
	// Another one would fork the chain, and the peers give back the first.
	isMyTurn := c.rt.isMyTurn() && c.CaughtUp()
	// Before looking at the clock: a peer that sees this node idle when the turn is over passes it
	c.producing.Store(isMyTurn)
	now, d := c.rt.nextTick()
	if d > 0 { // the clock was set back since catchUp has looked at it
		c.producing.Store(false)
		return
	}
	elapsed := -d
	le := c.logEntryWithHeadState().WithFields(log.Fields{
		"using_timestamp": now.Format(time.RFC3339Nano),
		"elapsed_seconds": elapsed.Seconds(),
	})

	defer func() {
		c.stat()
		c.pruneBlockCache()
		c.rt.IncNextTurn()
		c.producing.Store(false)
		c.ai.advance(c.rt.getMinValidHeight())
	}()

	le.Debug("run current turn")
	if elapsed < c.rt.period {
		// The turn before is settled, so that the billing includes its block. The next billing
		// covers the turns that this node only catches up with.
		c.rt.goFunc(func(context.Context) { c.bill(h - 1) })
	}
	if c.rt.getHead().Height < h-1 {
		le.Debug("a block will be skipped")
	}
	if !isMyTurn {
		return
	}
	if elapsed+c.rt.tick > c.rt.period {
		le.Warn("too much time elapsed in the new period, skip this block")
		return
	}
	if err := c.produceBlock(now); err != nil {
		le.WithError(err).Error("failed to produce block")
	}
}

// catchUp runs the turns that have begun, and settles each of them, the present one included. It
// returns false if the last one is not settled, because a peer did not answer, the producer has not
// begun or is not done, or this node failed to add its block, and if the chain stops.
func (c *Chain) catchUp() bool {
	for c.rt.ctx.Err() == nil {
		_, d := c.rt.nextTick() // before asking, so that the answer is final if the next turn has begun
		settled, err := c.settleTurn()
		if err != nil {
			c.logEntry().WithError(err).Error("error while settling the last turn")
		}
		if !settled || c.rt.ctx.Err() != nil {
			return false
		}
		if d <= 0 {
			c.runCurrentTurn()
		} else if _, d = c.rt.nextTick(); d > 0 { // the next turn may have begun before the answer
			return true
		}
	}
	return false
}

// mainCycle runs main cycle of the sql-chain.
func (c *Chain) mainCycle(ctx context.Context, caughtUp func()) {
	for ctx.Err() == nil {
		d := c.rt.tick / 10 // before asking again
		if c.catchUp() {
			c.settled.Store(true)
			if !c.CaughtUp() {
				var err error
				if c.isLeader { // a follower tries again with the next write
					err = c.st.RunEarly()
				}
				if err == nil {
					_, err = c.writesForBlock()
				}
				if err != nil {
					c.logEntry().WithError(err).Error("cannot serve this database")
				} else {
					c.caughtUp.Store(true)
					c.logEntry().WithField("next_offset", c.st.Seq()).Info("caught up")
					caughtUp()
				}
			}
			_, d = c.rt.nextTick()
		}
		time.Sleep(d)
	}
	c.logEntry().WithError(ctx.Err()).Info("abort main cycle")
}

// bill sends the billing of the blocks up to height h if that is up to this node.
func (c *Chain) bill(h int32) {
	var (
		index, total = c.rt.getIndexTotal()
		period       = int32(c.updatePeriod)
		le           = c.logEntryWithHeadState()
	)
	if h <= c.rt.getLastBillingHeight() || h%period != 0 || total <= 0 || h/period%total != index {
		return
	}
	if !c.billMutex.TryLock() {
		return // the next billing covers this one
	}
	defer c.billMutex.Unlock()
	ub, err := c.billing(h, c.rt.getHead().node)
	if err != nil {
		le.WithError(err).Error("billing failed")
		return
	}
	// allocate nonce
	nonceReq := &types.NextAccountNonceReq{}
	nonceResp := &types.NextAccountNonceResp{}
	nonceReq.Addr = *c.addr
	if err = rpc.RequestBP(route.MCCNextAccountNonce.String(), nonceReq, nonceResp); err != nil {
		// allocate nonce failed
		le.WithError(err).Warning("allocate nonce for transaction failed")
	}
	ub.Nonce = nonceResp.Nonce
	if err = ub.Sign(c.pk); err != nil {
		le.WithError(err).Warning("sign tx failed")
	}

	addTxReq := &types.AddTxReq{TTL: 1}
	addTxResp := &types.AddTxResp{}
	addTxReq.Tx = ub
	le.Debugf("nonce in bill: %d, addr: %s",
		addTxReq.Tx.GetAccountNonce(), addTxReq.Tx.GetAccountAddress())
	if err = rpc.RequestBP(route.MCCAddTx.String(), addTxReq, addTxResp); err != nil {
		le.WithError(err).Warning("send tx failed")
	}
}

// Start starts the main process of the sql-chain. It calls caughtUp once all turns that have begun are
// settled and, on the leader, all of its writes are there and executed. It waits a tick at most for that,
// because a peer may not answer.
func (c *Chain) Start(caughtUp func()) {
	c.rt.startService(c)
	done := make(chan struct{})
	c.rt.goFunc(func(ctx context.Context) {
		c.mainCycle(ctx, func() {
			caughtUp()
			close(done)
		})
	})
	select {
	case <-done:
	case <-time.After(c.rt.tick):
	}
	c.logEntryWithHeadState().Info("started successfully")
}

// CaughtUp tells whether the turns that had begun when the sql-chain started are settled and, on the
// leader, all of its writes are there and executed.
func (c *Chain) CaughtUp() bool {
	return c.caughtUp.Load()
}

// Stop stops the main process of the sql-chain.
func (c *Chain) Stop() (err error) {
	// Stop main process
	le := c.logEntry()
	le.Debug("stopping chain")
	c.rt.stop(c.databaseID)
	le.Debug("chain service and workers stopped")
	// Close state
	var ierr error
	if ierr = c.st.Close(); ierr != nil && err == nil {
		err = ierr
	}
	le.WithError(ierr).Debug("chain state storage closed")
	return
}

// FetchBlock fetches the block at specified height from local cache.
func (c *Chain) FetchBlock(height int32) (b *types.Block, err error) {
	if n := c.rt.getHead().node.ancestor(height); n != nil {
		return c.fetchBlockByIndexKey(n.indexKey())
	}
	return
}

// FetchBlockByCount fetches the block at specified count from local cache.
func (c *Chain) FetchBlockByCount(count int32) (b *types.Block, realCount int32, height int32, err error) {
	var n *blockNode

	if count < 0 {
		n = c.rt.getHead().node
	} else {
		n = c.rt.getHead().node.ancestorByCount(count)
	}

	if n != nil {
		b, err = c.fetchBlockByIndexKey(n.indexKey())
		if err != nil {
			return
		}

		height = n.height
		realCount = n.count
	}

	return
}

func (c *Chain) fetchBlockByIndexKey(indexKey []byte) (b *types.Block, err error) {
	k := utils.ConcatAll(c.metaBlockIndex, indexKey)
	var v []byte
	v, err = blkDB.Get(k, nil)
	if err != nil {
		err = fmt.Errorf("fetch block %s: %w", string(k), err)
		return
	}

	b = &types.Block{}
	err = utils.DecodeMsgPack(v, b)
	if err != nil {
		err = fmt.Errorf("fetch block %s: %w", string(k), err)
		return
	}

	return
}

// CheckAndPushNewBlock checks a block that a peer has sent, executes its writes and adds it to the chain.
// It returns an ErrBlockNotAdded if this node does not refuse the block, but failed to add it.
func (c *Chain) CheckAndPushNewBlock(block *types.Block) (err error) {
	height := c.rt.getHeightFromTime(block.Timestamp())
	head := c.rt.getHead()
	peers := c.rt.getPeers()
	total := int32(len(peers.Servers))
	next := func() int32 {
		if total > 0 {
			return (c.rt.getNextTurn() - 1) % total
		}
		return -1
	}()
	le := c.logEntryWithHeadState().WithFields(log.Fields{
		"block":       block.BlockHash().String(),
		"producer":    block.Producer(),
		"blocktime":   block.Timestamp().Format(time.RFC3339Nano),
		"blockheight": height,
		"blockparent": block.ParentHash().String(),
	})
	le.Debug("checking new block from other peer")

	if !block.ParentHash().IsEqual(&head.Head) || height != c.rt.getNextTurn()-1 {
		err = ErrInvalidBlock
		le.WithError(err).Error("invalid new block for the current chain")
		return ErrInvalidBlock
	}

	// Verify block signatures, which only checks them against the key that the block carries, or
	// none at all when signatures are bypassed: the checks below make sure that it is the key of
	// the producer.
	if err = block.Verify(); err != nil {
		le.WithError(err).Error("failed to verify block")
		return
	}
	signee := block.Signee()

	// Check block producer
	index, found := peers.Find(block.Producer())
	if !found {
		err = ErrUnknownProducer
		le.WithError(err).Error("unknown producer of new block")
		return ErrUnknownProducer
	}

	if index != next {
		err = ErrInvalidProducer
		le.WithFields(log.Fields{
			"expected": next,
			"actual":   index,
		}).WithError(err).Error("invalid producer of new block")
		return
	}

	// The node ID of the producer is derived from its key and nonce. The nonce comes from the
	// local key store, which the network layer fills when it authenticates a session with the
	// peer, so that checking the block does not wait on the network.
	var producer *proto.Node
	if producer, err = kms.GetNodeInfo(block.Producer()); err != nil {
		le.WithError(err).Error("failed to get the nonce of the block producer")
		return fmt.Errorf("%w: %w", ErrBlockNotAdded, err)
	}
	if !kms.IsIDPubNonceValid(block.SignedHeader.Producer.ToRawNodeID(), &producer.Nonce, signee) {
		err = ErrInvalidProducer
		le.WithError(err).Error("block is not signed by its producer")
		return
	}

	// Only the leader takes writes from clients and puts them in its blocks. The failed requests do not
	// matter here, because they are not replayed.
	if block.Producer() != peers.Leader && slices.ContainsFunc(block.QueryTxs, func(q *types.QueryAsTx) bool {
		return q.Request.Header.QueryType != types.ReadQuery
	}) {
		err = ErrInvalidProducer
		le.WithError(err).Error("block of a follower has a write")
		return
	}

	// The replay executes the members of the block without checking them
	if err = block.VerifyMembers(c.databaseID); err != nil {
		le.WithError(err).Error("failed to verify block members")
		return
	}

	// TODO(leventeliu): check if too many periods are skipped or store block for future use.
	// if height-c.rt.getHead().Height > X {
	// 	...
	// }

	// Replicate local state from the new block. If that fails, the block can be at fault as well as this
	// node, but its producer has signed it, so the other peers may have it.
	if err = c.st.ReplayBlock(block); err != nil {
		le.WithError(err).Error("failed to replay new block")
		return fmt.Errorf("%w: %w", ErrBlockNotAdded, err)
	}
	if err = c.pushBlock(block); err != nil {
		return fmt.Errorf("%w: %w", ErrBlockNotAdded, err)
	}
	return
}

// VerifyAndPushAckedQuery verifies a acknowledged and signed query, and pushed it if valid.
func (c *Chain) VerifyAndPushAckedQuery(ack *types.SignedAckHeader) (err error) {
	// TODO(leventeliu): check ack.
	if c.rt.queryTimeIsExpired(ack.GetResponseTimestamp()) {
		err = fmt.Errorf("Verify ack query, min valid height %d, ack height %d: %w",
			c.rt.getMinValidHeight(), c.rt.getHeightFromTime(ack.Timestamp), ErrQueryExpired)
		return
	}

	if err = ack.Verify(); err != nil {
		return
	}

	if err = c.register(ack); err != nil {
		err = fmt.Errorf("register ack %v: %w", ack.Hash(), err)
	}
	return
}

// UpdatePeers updates peer list of the sql-chain.
func (c *Chain) UpdatePeers(peers *proto.Peers) error {
	return c.rt.updatePeers(peers)
}

// Query queries req from local chain state and publishes the response for pooled queries.
// The returned response must not be modified after publication.
func (c *Chain) Query(
	req *types.Request, isLeader bool) (resp *types.Response, err error,
) {
	// TODO(leventeliu): we're using an external context passed by request. Make sure that
	// cancelling will be propagated to this context before chain instance stops.
	// update metrics
	c.expVars.Get(mwMinerChainRequestsCount).(mw.Metric).Add(1)

	var tracker *x.QueryTracker
	if tracker, resp, err = c.st.QueryWithContext(req.GetContext(), req, isLeader); err != nil {
		return
	}
	if tracker == nil { // a write, whose response keepWrite has completed
		return
	}
	if err = c.completeResponse(resp); err != nil {
		return
	}
	// Block producing must not depend on the caller receiving or indexing the response.
	tracker.UpdateResp(resp)
	return
}

// Seq returns the offset of the next write.
func (c *Chain) Seq() uint64 {
	return c.st.Seq()
}

// WriteAt executes a write that has its offset from the leader, or keeps it until this node has the
// writes before it. It cannot be canceled.
func (c *Chain) WriteAt(req *types.Request, offset uint64, isLeader bool) (resp *types.Response, err error) {
	c.expVars.Get(mwMinerChainRequestsCount).(mw.Metric).Add(1)
	return c.st.WriteAt(req, offset, isLeader)
}

func (c *Chain) completeResponse(resp *types.Response) (err error) {
	resp.Header.ResponseAccount = *c.addr
	if err = resp.BuildHash(); err != nil {
		err = fmt.Errorf("failed to build response hash: %w", err)
	}
	return
}

// AddResponse addes a response to the ackIndex, awaiting for acknowledgement.
func (c *Chain) AddResponse(resp *types.SignedResponseHeader) (err error) {
	return c.ai.addResponse(c.rt.getHeightFromTime(resp.GetRequestTimestamp()), resp)
}

func (c *Chain) register(ack *types.SignedAckHeader) (err error) {
	return c.ai.register(c.rt.getHeightFromTime(ack.GetRequestTimestamp()), ack)
}

func (c *Chain) remove(ack *types.SignedAckHeader) (err error) {
	return c.ai.remove(c.rt.getHeightFromTime(ack.GetRequestTimestamp()), ack)
}

func (c *Chain) pruneBlockCache() {
	var (
		head     = c.rt.getHead().node
		nextTurn = c.rt.getNextTurn()
		lastCnt  int32
	)
	if head == nil {
		return
	}
	lastCnt = nextTurn - c.rt.blockCacheTTL
	if h := c.rt.getLastBillingHeight(); h < lastCnt {
		lastCnt = h // also keep cache for billing if possible
	}
	// Move to last count position
	for ; head != nil && head.count > lastCnt; head = head.parent {
	}
	// Prune block references
	for ; head != nil && head.clear(); head = head.parent {
		atomic.AddInt32(&c.cachedBlockCount, -1)
	}
}

func (c *Chain) stat() {
	var (
		ic, rc, tc = c.ai.stats()
		bc         = atomic.LoadInt32(&c.cachedBlockCount)
	)
	// Print chain stats
	c.logEntry().WithFields(log.Fields{
		"multiIndex_count":      ic,
		"response_header_count": rc,
		"query_tracker_count":   tc,
		"cached_block_count":    bc,
	}).Info("chain mem stats")
	// Print xeno stats
	c.st.Stat(c.databaseID)
}

func (c *Chain) billing(h int32, node *blockNode) (ub *types.UpdateBilling, err error) {
	le := c.logEntryWithHeadState()
	le.WithFields(log.Fields{"given_height": h}).Info("begin to billing")
	var (
		i, j      uint64
		iter      *blockNode
		minerAddr proto.AccountAddress
		userAddr  proto.AccountAddress
		minHeight = c.rt.getLastBillingHeight()
		usersMap  = make(map[proto.AccountAddress]uint64)
		minersMap = make(map[proto.AccountAddress]map[proto.AccountAddress]uint64)
	)

	for iter = node; iter != nil && iter.height > h; iter = iter.parent {
	}
	for iter != nil && iter.height > minHeight {
		var block = iter.load()
		// Not cached, recover from storage
		if block == nil {
			if block, err = c.FetchBlock(iter.height); err != nil {
				return
			}
		}
		for _, tx := range block.QueryTxs {
			minerAddr = tx.Response.ResponseAccount
			if userAddr, err = crypto.PubKeyHash(tx.Request.Header.Signee); err != nil {
				le.WithError(err).Warning("billing fail: miner addr")
				return
			}

			if _, ok := minersMap[userAddr]; !ok {
				minersMap[userAddr] = make(map[proto.AccountAddress]uint64)
			}
			if tx.Request.Header.QueryType == types.ReadQuery {
				minersMap[userAddr][minerAddr] += tx.Response.RowCount
				usersMap[userAddr] += tx.Response.RowCount
			} else {
				minersMap[userAddr][minerAddr] += uint64(tx.Response.AffectedRows)
				usersMap[userAddr] += uint64(tx.Response.AffectedRows)
			}
		}

		for _, req := range block.FailedReqs {
			if minerAddr, err = crypto.PubKeyHash(block.Signee()); err != nil {
				le.WithError(err).Warning("billing fail: miner addr")
				return
			}
			if userAddr, err = crypto.PubKeyHash(req.Header.Signee); err != nil {
				le.WithError(err).Warning("billing fail: user addr")
				return
			}
			if _, ok := minersMap[userAddr]; !ok {
				minersMap[userAddr] = make(map[proto.AccountAddress]uint64)
			}

			minersMap[userAddr][minerAddr] += uint64(len(req.Payload.Queries))
			usersMap[userAddr] += uint64(len(req.Payload.Queries))
		}
		iter = iter.parent
	}

	ub = types.NewUpdateBilling(&types.UpdateBillingHeader{
		Users: make([]*types.UserCost, len(usersMap)),
	})
	ub.Version = int32(ub.HSPDefaultVersion())

	i = 0
	j = 0
	for userAddr, cost := range usersMap {
		le.Debugf("user %s, cost %d", userAddr.String(), cost)
		ub.Users[i] = &types.UserCost{
			User: userAddr,
			Cost: cost,
		}
		miners := minersMap[userAddr]
		ub.Users[i].Miners = make([]*types.MinerIncome, len(miners))

		for k1, v1 := range miners {
			ub.Users[i].Miners[j] = &types.MinerIncome{
				Miner:  k1,
				Income: v1,
			}
			j++
		}
		j = 0
		i++
	}
	ub.Receiver, err = c.databaseID.AccountAddress()
	ub.Range.From = uint32(minHeight)
	ub.Range.To = uint32(h)
	return
}

// SetLastBillingHeight sets the last billing height of this chain instance.
func (c *Chain) SetLastBillingHeight(h int32) {
	c.logEntryWithHeadState().WithFields(
		log.Fields{"new_height": h}).Debug("set last billing height")
	c.rt.setLastBillingHeight(h)
}

func (c *Chain) logEntry() *log.Entry {
	return log.WithFields(log.Fields{
		"db":     c.databaseID,
		"peer":   c.rt.getPeerInfoString(),
		"offset": c.rt.getChainTimeString(),
	})
}

func (c *Chain) logEntryWithHeadState() *log.Entry {
	return log.WithFields(log.Fields{
		"db":          c.databaseID,
		"peer":        c.rt.getPeerInfoString(),
		"offset":      c.rt.getChainTimeString(),
		"curr_turn":   c.rt.getNextTurn(),
		"head_height": c.rt.getHead().Height,
		"head_block":  c.rt.getHead().Head.String(),
	})
}

func (c *Chain) updateMetrics() {
	head := c.rt.getHead()
	c.expVars.Get(mwMinerChainBlockCount).(*expvar.Int).Set(int64(head.node.count))
	c.expVars.Get(mwMinerChainBlockHeight).(*expvar.Int).Set(int64(head.Height))
	c.expVars.Get(mwMinerChainBlockHash).(*expvar.String).Set(head.Head.String())

	b := head.node.load()
	if b == nil {
		// load manually
		var err error
		b, err = c.FetchBlock(head.Height)
		if err != nil {
			return
		}
	}

	c.expVars.Get(mwMinerChainBlockTimestamp).(*expvar.String).Set(b.Timestamp().String())
}
