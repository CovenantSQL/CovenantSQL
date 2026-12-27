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
	"bytes"
	"errors"
	"math/rand"
	"reflect"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/utils"
)

func TestSignAndVerify(t *testing.T) {
	block, err := CreateRandomBlock(genesisHash, false)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if err = block.Verify(); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	block.SignedHeader.HSV.DataHash[0]++

	if err = block.Verify(); !errors.Is(err, verifier.ErrHashValueNotMatch) {
		t.Fatalf("unexpected error: %v", err)
	}

	block.Acks = append(block.Acks, &SignedAckHeader{
		DefaultHashSignVerifierImpl: verifier.DefaultHashSignVerifierImpl{
			DataHash: hash.Hash{0x01},
		},
	})

	if err = block.Verify(); err != ErrMerkleRootVerification {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestVerifyNilMembers(t *testing.T) {
	Convey("A block with a nil member should not verify", t, func() {
		block, err := CreateRandomBlock(genesisHash, false)
		So(err, ShouldBeNil)
		Convey("A nil failed request", func() {
			block.FailedReqs = []*Request{nil}
			So(block.Verify(), ShouldEqual, ErrNilBlockMember)
		})
		Convey("A nil query", func() {
			block.QueryTxs = []*QueryAsTx{nil}
			So(block.Verify(), ShouldEqual, ErrNilBlockMember)
		})
		Convey("A nil query response", func() {
			block.QueryTxs = []*QueryAsTx{{Request: &Request{}}}
			So(block.Verify(), ShouldEqual, ErrNilBlockMember)
		})
		Convey("A nil ack", func() {
			block.Acks = []*SignedAckHeader{nil}
			So(block.Verify(), ShouldEqual, ErrNilBlockMember)
		})
		Convey("A nil query request in a block that its producer signed", func() {
			priv, _, err := asymmetric.GenSecp256k1KeyPair()
			So(err, ShouldBeNil)
			block.QueryTxs = []*QueryAsTx{{Response: &SignedResponseHeader{}}}
			So(block.PackAndSignBlock(priv), ShouldBeNil)
			So(block.Verify(), ShouldEqual, ErrNilBlockMember)
		})
	})
}

// buildBlockWithMembers returns a block with a failed request, a write and an ack.
func buildBlockWithMembers() (b *Block, err error) {
	var (
		failed = buildRequest(WriteQuery, []Query{buildQuery("INSERT INTO missing VALUES (?)", 1)})
		write  = buildRequest(WriteQuery, []Query{buildQuery("INSERT INTO t VALUES (?, ?, ?, ?, ?, ?, ?)",
			nil, true, int64(-1), 1.5, "text", []byte("blob"), time.Now().UTC())})
		resp = buildResponse(&write.Header, nil, nil, nil)
		ack  = &SignedAckHeader{AckHeader: AckHeader{
			Response: resp.Header.ResponseHeader, ResponseHash: resp.Header.Hash(), Timestamp: time.Now().UTC(),
		}}
	)
	// The RPC server sets the node that sent a request
	failed.Envelope.NodeID = &proto.RawNodeID{Hash: hash.Hash{1}}
	write.Envelope.NodeID = &proto.RawNodeID{Hash: hash.Hash{2}}
	if err = ack.Sign(testingPrivateKey); err != nil {
		return
	}
	if b, err = CreateRandomBlock(genesisHash, false); err != nil {
		return
	}
	b.FailedReqs = []*Request{failed}
	b.QueryTxs = []*QueryAsTx{{Request: write, Response: &resp.Header}}
	b.Acks = []*SignedAckHeader{ack}
	err = b.PackAndSignBlock(testingPrivateKey)
	return
}

func TestVerifyChangedMembers(t *testing.T) {
	otherKey, _, err := asymmetric.GenSecp256k1KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	Convey("Given a block as a peer receives it", t, func() {
		origin, err := buildBlockWithMembers()
		So(err, ShouldBeNil)
		enc, err := utils.EncodeMsgPack(origin)
		So(err, ShouldBeNil)
		block := &Block{}
		So(utils.DecodeMsgPack(enc.Bytes(), block), ShouldBeNil)
		So(block.Verify(), ShouldBeNil)

		query := block.QueryTxs[0]
		for name, change := range map[string]func(){
			"the statement of a query":     func() { query.Request.Payload.Queries[0].Pattern = "DROP TABLE t" },
			"an argument of a query":       func() { query.Request.Payload.Queries[0].Args[4].Value = "other" },
			"the type of a query":          func() { query.Request.Header.QueryType = ReadQuery },
			"the sender of a query":        func() { query.Request.Envelope.NodeID.Hash[0]++ },
			"the signature of a query":     func() { query.Request.Header.Signature = nil },
			"the signee of a query":        func() { query.Request.Header.Signee = otherKey.PubKey() },
			"the signer of a query":        func() { _ = query.Request.Sign(otherKey) },
			"the row count of a response":  func() { query.Response.RowCount++ },
			"the rows that a query wrote":  func() { query.Response.AffectedRows++ },
			"the log offset of a response": func() { query.Response.LogOffset++ },
			"the account of a response":    func() { query.Response.ResponseAccount[0]++ },
			"a failed request":             func() { block.FailedReqs[0].Payload.Queries = nil },
			"the signature of an ack":      func() { block.Acks[0].Signature = nil },
			"the number of acks":           func() { block.Acks = append(block.Acks, block.Acks[0]) },
		} {
			Convey("It should not verify after a change of "+name, func() {
				change()
				So(block.Verify(), ShouldEqual, ErrMerkleRootVerification)
			})
		}
	})
}

func TestVerifyMembers(t *testing.T) {
	Convey("Given a block that its producer signed", t, func() {
		block, err := buildBlockWithMembers()
		So(err, ShouldBeNil)
		const dbID = proto.DatabaseID("db")
		query := block.QueryTxs[0]
		ack := block.Acks[0]

		Convey("The members should verify at the producer and at a peer", func() {
			So(block.VerifyMembers(dbID), ShouldBeNil)
			enc, err := utils.EncodeMsgPack(block)
			So(err, ShouldBeNil)
			received := &Block{}
			So(utils.DecodeMsgPack(enc.Bytes(), received), ShouldBeNil)
			So(received.VerifyMembers(dbID), ShouldBeNil)
		})

		for name, test := range map[string]struct {
			change func()
			err    error
		}{
			"an unsigned query": {
				func() { query.Request.Header.Signature = nil }, verifier.ErrSignatureNotMatch,
			},
			"a query with another statement than the signed one": {
				func() { query.Request.Payload.Queries[0].Pattern = "DROP TABLE t" }, verifier.ErrHashValueNotMatch,
			},
			"an unsigned failed request": {
				func() { block.FailedReqs[0].Header.Signature = nil }, verifier.ErrSignatureNotMatch,
			},
			"an unsigned ack": {
				func() { ack.Signature = nil }, verifier.ErrSignatureNotMatch,
			},
			"an ack of another response than the one that it holds": {
				func() {
					ack.ResponseHash[0]++
					So(ack.Sign(testingPrivateKey), ShouldBeNil)
				}, verifier.ErrHashValueNotMatch,
			},
			"an ack that holds another request hash than that of its request": {
				func() {
					ack.Response.RequestHash = hash.Hash{}
					So(buildHash(&ack.Response, &ack.ResponseHash), ShouldBeNil)
					So(ack.Sign(testingPrivateKey), ShouldBeNil)
				}, verifier.ErrHashValueNotMatch,
			},
			"a query for another database": {
				func() {
					query.Request.Header.DatabaseID = "other"
					So(query.Request.Sign(testingPrivateKey), ShouldBeNil)
				}, ErrDatabaseNotMatch,
			},
			"a failed request for another database": {
				func() {
					block.FailedReqs[0].Header.DatabaseID = "other"
					So(block.FailedReqs[0].Sign(testingPrivateKey), ShouldBeNil)
				}, ErrDatabaseNotMatch,
			},
			"an ack for another database": {
				func() {
					ack.Response.Request.DatabaseID = "other"
					So(buildHash(&ack.Response.Request, &ack.Response.RequestHash), ShouldBeNil)
					So(buildHash(&ack.Response, &ack.ResponseHash), ShouldBeNil)
					So(ack.Sign(testingPrivateKey), ShouldBeNil)
				}, ErrDatabaseNotMatch,
			},
			"a response with another hash": {
				func() { query.Response.RowCount++ }, verifier.ErrHashValueNotMatch,
			},
			"a response to another request": {
				func() { query.Request = block.FailedReqs[0] }, ErrHashVerification,
			},
			"a response with the header of another request": {
				func() {
					query.Response.Request.SeqNo++
					So(query.Response.BuildHash(), ShouldBeNil)
				}, verifier.ErrHashValueNotMatch,
			},
		} {
			Convey("The members should not verify with "+name, func() {
				test.change()
				So(block.PackAndSignBlock(testingPrivateKey), ShouldBeNil)
				So(block.Verify(), ShouldBeNil)
				So(errors.Is(block.VerifyMembers(dbID), test.err), ShouldBeTrue)
			})
		}
	})
}

func TestHeaderMarshalUnmarshaler(t *testing.T) {
	block, err := CreateRandomBlock(genesisHash, false)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	origin := &block.SignedHeader.Header
	enc, err := utils.EncodeMsgPack(origin)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	dec := &Header{}
	if err = utils.DecodeMsgPack(enc.Bytes(), dec); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts1, err := origin.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts2, err := dec.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if !bytes.Equal(bts1, bts2) {
		t.Fatal("hash not stable")
	}

	if !reflect.DeepEqual(origin, dec) {
		t.Fatalf("values don't match:\n\tv1 = %+v\n\tv2 = %+v", origin, dec)
	}
}

func TestSignedHeaderMarshaleUnmarshaler(t *testing.T) {
	block, err := CreateRandomBlock(genesisHash, false)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	origin := &block.SignedHeader
	enc, err := utils.EncodeMsgPack(origin)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	dec := &SignedHeader{}

	if err = utils.DecodeMsgPack(enc.Bytes(), dec); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts1, err := origin.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts2, err := dec.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if !bytes.Equal(bts1, bts2) {
		t.Fatal("hash not stable")
	}

	if !reflect.DeepEqual(origin.Header, dec.Header) {
		t.Fatalf("values don't match:\n\tv1 = %+v\n\tv2 = %+v", origin.Header, dec.Header)
	}

	if err = origin.Verify(); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if err = dec.Verify(); err != nil {
		t.Fatalf("error occurred: %v", err)
	}
}

func TestBlockMarshalUnmarshaler(t *testing.T) {
	origin, err := CreateRandomBlock(genesisHash, false)
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}
	origin2, err := CreateRandomBlock(genesisHash, false)
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	blocks := make(Blocks, 0, 2)
	blocks = append(blocks, origin)
	blocks = append(blocks, origin2)
	blocks = append(blocks, nil)

	blocks2 := make(Blocks, 0, 2)
	blocks2 = append(blocks2, origin)
	blocks2 = append(blocks2, origin2)
	blocks2 = append(blocks2, nil)

	bts1, err := blocks.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts2, err := blocks2.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if !bytes.Equal(bts1, bts2) {
		t.Fatal("hash not stable")
	}

	enc, err := utils.EncodeMsgPack(origin)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	dec := &Block{}

	if err = utils.DecodeMsgPack(enc.Bytes(), dec); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts1, err = origin.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	bts2, err = dec.MarshalHash()
	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if !bytes.Equal(bts1, bts2) {
		t.Fatal("hash not stable")
	}

	if !reflect.DeepEqual(origin, dec) {
		t.Fatalf("values don't match:\n\tv1 = %+v\n\tv2 = %+v", origin, dec)
	}
}

func TestGenesis(t *testing.T) {
	genesis, err := CreateRandomBlock(genesisHash, true)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if err = genesis.VerifyAsGenesis(); err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	// Test non-genesis block
	genesis, err = CreateRandomBlock(genesisHash, false)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	if err = genesis.VerifyAsGenesis(); err != nil {
		t.Logf("Error occurred as expected: %v", err)
	} else {
		t.Fatal("unexpected result: returned nil while expecting an error")
	}

	// Test altered block
	genesis, err = CreateRandomBlock(genesisHash, true)

	if err != nil {
		t.Fatalf("error occurred: %v", err)
	}

	rand.Read(genesis.SignedHeader.ParentHash[:])

	if err = genesis.VerifyAsGenesis(); err != nil {
		t.Logf("Error occurred as expected: %v", err)
	} else {
		t.Fatal("unexpected result: returned nil while expecting an error")
	}
}

func Test(t *testing.T) {
	Convey("CalcNextID should return correct id of each testing block", t, func() {
		var (
			nextid uint64
			ok     bool

			cases = [...]struct {
				block  *Block
				nextid uint64
				ok     bool
			}{
				{
					block: &Block{
						QueryTxs: []*QueryAsTx{},
					},
					nextid: 0,
					ok:     false,
				}, {
					block: &Block{
						QueryTxs: nil,
					},
					nextid: 0,
					ok:     false,
				}, {
					block: &Block{
						QueryTxs: []*QueryAsTx{
							&QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: ReadQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 10),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 0,
									},
								},
							},
						},
					},
					nextid: 0,
					ok:     false,
				}, {
					block: &Block{
						QueryTxs: []*QueryAsTx{
							&QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: WriteQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 10),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 0,
									},
								},
							},
						},
					},
					nextid: 10,
					ok:     true,
				}, {
					block: &Block{
						QueryTxs: []*QueryAsTx{
							&QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: ReadQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 10),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 0,
									},
								},
							}, &QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: WriteQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 10),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 0,
									},
								},
							}, &QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: ReadQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 10),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 10,
									},
								},
							}, &QueryAsTx{
								Request: &Request{
									Header: SignedRequestHeader{
										RequestHeader: RequestHeader{
											QueryType: WriteQuery,
										},
									},
									Payload: RequestPayload{
										Queries: make([]Query, 20),
									},
								},
								Response: &SignedResponseHeader{
									ResponseHeader: ResponseHeader{
										LogOffset: 10,
									},
								},
							},
						},
					},
					nextid: 30,
					ok:     true,
				},
			}
		)

		for _, v := range cases {
			nextid, ok = v.block.CalcNextID()
			So(ok, ShouldEqual, v.ok)
			if ok {
				So(nextid, ShouldEqual, v.nextid)
			}
		}
	})
}
