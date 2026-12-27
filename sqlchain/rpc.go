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
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
)

// ChainRPCService defines a sql-chain RPC server.
type ChainRPCService struct {
	chain *Chain
}

// FetchBlockReq defines a request of the FetchBlock RPC method.
type FetchBlockReq struct {
	Height int32
}

// FetchBlockResp defines a response of the FetchBlock RPC method.
type FetchBlockResp struct {
	Block *types.Block

	// NextTurn is the next turn of the peer, or the one after its first block above the requested
	// height. The peer has settled all turns before NextTurn-1, and has no block from the requested
	// height up to there, except for Block. If NextTurn-1 was its own turn, it has made no other block
	// in it.
	NextTurn int32
	// Producing tells whether the peer is making the block of its next turn.
	Producing bool
}

// FetchBlock fetches a known block for caller, which must be a peer of the sql-chain.
func (s *ChainRPCService) FetchBlock(
	caller proto.NodeID, req *FetchBlockReq, resp *FetchBlockResp) (err error) {
	if _, found := s.chain.rt.getPeers().Find(caller); !found {
		return ErrNotPeer
	}
	// In this order, because a block is pushed before its turn ends
	resp.NextTurn = s.chain.rt.getNextTurn()
	resp.Producing = s.chain.producing.Load()
	if !s.chain.caughtUp.Load() {
		// This node may have made a block in its last turn and lost it with its data. It knows
		// better once it has asked the others.
		resp.NextTurn--
	}
	for n := s.chain.rt.getHead().node; n != nil && n.height > req.Height; n = n.parent {
		resp.NextTurn = n.height + 1
	}
	resp.Block, err = s.chain.FetchBlock(req.Height)
	return
}
