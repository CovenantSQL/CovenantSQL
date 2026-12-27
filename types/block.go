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

package types

import (
	"fmt"
	"time"

	ca "github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	"github.com/CovenantSQL/CovenantSQL/merkle"
	"github.com/CovenantSQL/CovenantSQL/proto"
)

//go:generate hsp

// Header is a block header.
type Header struct {
	Version     int32
	Producer    proto.NodeID
	GenesisHash hash.Hash
	ParentHash  hash.Hash
	MerkleRoot  hash.Hash
	Timestamp   time.Time
}

// SignedHeader is block header along with its producer signature.
type SignedHeader struct {
	Header
	HSV verifier.DefaultHashSignVerifierImpl
}

// Sign calls DefaultHashSignVerifierImpl to calculate header hash and sign it with signer.
func (s *SignedHeader) Sign(signer *ca.PrivateKey) error {
	return s.HSV.Sign(&s.Header, signer)
}

// Verify verifies the signature of the signed header.
func (s *SignedHeader) Verify() error {
	return s.HSV.Verify(&s.Header)
}

// VerifyHash verifies the hash of the signed header.
func (s *SignedHeader) VerifyHash() error {
	return s.HSV.VerifyHash(&s.Header)
}

// ComputeHash computes the hash of the signed header.
func (s *SignedHeader) ComputeHash() error {
	return s.HSV.SetHash(&s.Header)
}

// QueryAsTx defines a tx struct which is combined with request and signed response header
// for block.
type QueryAsTx struct {
	Request  *Request
	Response *SignedResponseHeader
}

// Block is a node of blockchain.
type Block struct {
	SignedHeader SignedHeader
	FailedReqs   []*Request
	QueryTxs     []*QueryAsTx
	Acks         []*SignedAckHeader
}

// CalcNextID calculates the next query id by examinating every query in block, and adds write
// query number to the last offset.
//
// TODO(leventeliu): too tricky. Consider simply adding next id to each block header.
func (b *Block) CalcNextID() (id uint64, ok bool) {
	for _, v := range b.QueryTxs {
		if v.Request.Header.QueryType == WriteQuery {
			var nid = v.Response.LogOffset + uint64(len(v.Request.Payload.Queries))
			if nid > id {
				id = nid
			}
			ok = true
		}
	}
	return
}

// PackAndSignBlock generates the signature for the Block from the given PrivateKey.
func (b *Block) PackAndSignBlock(signer *ca.PrivateKey) (err error) {
	// Calculate merkle root
	if b.SignedHeader.MerkleRoot, err = b.computeMerkleRoot(); err != nil {
		return
	}
	return b.SignedHeader.Sign(signer)
}

// PackAsGenesis generates the hash of the genesis block.
func (b *Block) PackAsGenesis() (err error) {
	return b.SignedHeader.ComputeHash()
}

// Verify rejects nil members and verifies the merkle root and header signature of the block.
func (b *Block) Verify() (err error) {
	// Reject nil members, which computing the merkle root and replaying the block dereference.
	for _, r := range b.FailedReqs {
		if r == nil {
			return ErrNilBlockMember
		}
	}
	for _, q := range b.QueryTxs {
		if q == nil || q.Request == nil || q.Response == nil {
			return ErrNilBlockMember
		}
	}
	for _, a := range b.Acks {
		if a == nil {
			return ErrNilBlockMember
		}
	}
	// Verify merkle root
	merkleRoot, err := b.computeMerkleRoot()
	if err != nil {
		return
	}
	if !merkleRoot.IsEqual(&b.SignedHeader.MerkleRoot) {
		return ErrMerkleRootVerification
	}
	return b.SignedHeader.Verify()
}

// VerifyMembers verifies the requests and acks in the block: their hashes and signatures, that they
// are for database dbID and that each response is to its request. It must depend on nothing but the
// block and its chain, so that all peers refuse the same blocks. Call Verify first, which rejects nil
// members.
func (b *Block) VerifyMembers(dbID proto.DatabaseID) (err error) {
	for _, r := range b.FailedReqs {
		if r.Header.DatabaseID != dbID {
			return ErrDatabaseNotMatch
		}
		if err = r.Verify(); err != nil {
			return
		}
	}
	for _, q := range b.QueryTxs {
		if q.Request.Header.DatabaseID != dbID {
			return ErrDatabaseNotMatch
		}
		if err = q.Request.Verify(); err != nil {
			return
		}
		reqHash := q.Request.Header.Hash()
		if !q.Response.RequestHash.IsEqual(&reqHash) {
			return ErrHashVerification
		}
		if err = verifyHash(&q.Response.Request, &reqHash); err != nil {
			return
		}
		if err = q.Response.VerifyHash(); err != nil {
			return
		}
	}
	for _, a := range b.Acks {
		if a.Response.Request.DatabaseID != dbID {
			return ErrDatabaseNotMatch
		}
		if err = a.Verify(); err != nil {
			return
		}
	}
	return
}

// VerifyAsGenesis verifies the block as a genesis block.
func (b *Block) VerifyAsGenesis() (err error) {
	if !b.SignedHeader.Producer.IsEmpty() {
		// not empty
		return fmt.Errorf("invalid producer: %w", ErrInvalidGenesis)
	}
	if !b.SignedHeader.GenesisHash.IsEqual(&hash.Hash{}) {
		// not empty
		return fmt.Errorf("invalid genesis hash: %w", ErrInvalidGenesis)
	}
	if !b.SignedHeader.ParentHash.IsEqual(&hash.Hash{}) {
		// not empty
		return fmt.Errorf("invalid parent hash: %w", ErrInvalidGenesis)
	}
	if !b.SignedHeader.MerkleRoot.IsEqual(&hash.Hash{}) {
		// not empty
		return fmt.Errorf("invalid merkle root: %w", ErrInvalidGenesis)
	}

	return b.SignedHeader.VerifyHash()
}

// Timestamp returns the timestamp field of the block header.
func (b *Block) Timestamp() time.Time {
	return b.SignedHeader.Timestamp
}

// Producer returns the producer field of the block header.
func (b *Block) Producer() proto.NodeID {
	return b.SignedHeader.Producer
}

// ParentHash returns the parent hash field of the block header.
func (b *Block) ParentHash() *hash.Hash {
	return &b.SignedHeader.ParentHash
}

// BlockHash returns the parent hash field of the block header.
func (b *Block) BlockHash() *hash.Hash {
	return &b.SignedHeader.HSV.DataHash
}

// GenesisHash returns the parent hash field of the block header.
func (b *Block) GenesisHash() *hash.Hash {
	return &b.SignedHeader.GenesisHash
}

// Signee returns the signee field  of the block signed header.
func (b *Block) Signee() *ca.PublicKey {
	return b.SignedHeader.HSV.Signee
}

// computeMerkleRoot commits to the complete members of the block, not only to the hashes that they
// carry. The lists need no separator, because the encodings of a request, a query and an ack never
// match.
func (b *Block) computeMerkleRoot() (root hash.Hash, err error) {
	members := make([]canMarshalHash, 0, len(b.FailedReqs)+len(b.QueryTxs)+len(b.Acks))
	for _, r := range b.FailedReqs {
		members = append(members, r)
	}
	for _, q := range b.QueryTxs {
		members = append(members, q)
	}
	for _, a := range b.Acks {
		members = append(members, a)
	}
	hs := make([]*hash.Hash, len(members))
	for i, m := range members {
		hs[i] = new(hash.Hash)
		if err = buildHash(m, hs[i]); err != nil {
			return
		}
	}
	return *merkle.NewMerkle(hs).GetRoot(), nil
}

// Blocks is Block (reference) array.
type Blocks []*Block
