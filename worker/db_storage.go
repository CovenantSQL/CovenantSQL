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
	"bytes"
	"container/list"
	"fmt"

	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
)

// Following contains storage related logic extracted from main database instance definition.

// EncodePayload implements kayak.types.Handler.EncodePayload.
func (db *Database) EncodePayload(request interface{}) (data []byte, err error) {
	var buf *bytes.Buffer

	if buf, err = utils.EncodeMsgPack(request); err != nil {
		err = fmt.Errorf("encode request failed: %w", err)
		return
	}

	data = buf.Bytes()
	return
}

// DecodePayload implements kayak.types.Handler.DecodePayload.
func (db *Database) DecodePayload(data []byte) (request interface{}, err error) {
	var req *types.Request

	if err = utils.DecodeMsgPack(data, &req); err != nil {
		err = fmt.Errorf("decode request failed: %w", err)
		return
	}

	// nil if data is a msgpack nil, which Check and Commit refuse
	request = req

	return
}

// Check implements kayak.types.Handler.Check.
func (db *Database) Check(rawReq interface{}) (err error) {
	var req *types.Request
	var ok bool
	if req, ok = rawReq.(*types.Request); !ok || req == nil {
		err = fmt.Errorf("invalid request payload: %w", ErrInvalidRequest)
		return
	}

	// verify signature, check time/sequence only
	if err = req.Verify(); err != nil {
		return
	}

	// verify timestamp
	nowTime := getLocalTime()
	minTime := nowTime.Add(-db.cfg.MaxWriteTimeGap)
	maxTime := nowTime.Add(db.cfg.MaxWriteTimeGap)

	if req.Header.Timestamp.Before(minTime) || req.Header.Timestamp.After(maxTime) {
		err = fmt.Errorf("invalid request time: %w", ErrInvalidRequest)
		return
	}

	// verify sequence
	if err = db.verifySequence(req.Header.ConnectionID, req.Header.SeqNo); err != nil {
		return
	}

	// record sequence
	db.recordSequence(req.Header.ConnectionID, req.Header.SeqNo)

	return
}

// Seq implements kayak.types.Handler.Seq.
func (db *Database) Seq() uint64 {
	return db.chain.Seq()
}

// Commit implements kayak.types.Handler.Commit.
func (db *Database) Commit(rawReq interface{}, offset uint64, isLeader bool) (result interface{}, err error) {
	// convert query and check syntax
	var (
		req *types.Request
		ok  bool
	)
	if req, ok = rawReq.(*types.Request); !ok || req == nil {
		err = fmt.Errorf("invalid request payload: %w", ErrInvalidRequest)
		return
	}

	// a follower that missed a log fetches it from the leader and does not run Check on it
	if err = req.Verify(); err != nil {
		return
	}
	if req.Header.DatabaseID != db.dbID {
		err = fmt.Errorf("request for database %s: %w", req.Header.DatabaseID, ErrInvalidRequest)
		return
	}

	// execute
	result, err = db.chain.WriteAt(req, offset, isLeader)
	return
}

// OffsetOf implements kayak.types.Handler.OffsetOf.
func (db *Database) OffsetOf(rawReq interface{}) (offset uint64, ok bool, err error) {
	req, _ := rawReq.(*types.Request)
	if req == nil {
		err = fmt.Errorf("invalid request payload: %w", ErrInvalidRequest)
		return
	}
	return db.chain.OffsetOf(req)
}

func (db *Database) recordSequence(connID uint64, seqNo uint64) {
	db.connSeqs.Store(connID, seqNo)
}

func (db *Database) verifySequence(connID uint64, seqNo uint64) (err error) {
	var data interface{}
	var ok bool
	var lastSeq uint64

	if data, ok = db.connSeqs.Load(connID); ok {
		lastSeq, _ = data.(uint64)

		if seqNo <= lastSeq {
			return ErrInvalidRequestSeq
		}
	}

	return
}

func (db *Database) evictSequences() {
	m := make(map[uint64]*list.Element)
	l := list.New()

	for connSeq := range db.connSeqEvictCh {
		if e, ok := m[connSeq]; ok {
			l.MoveToFront(e)
			return
		}

		e := l.PushFront(connSeq)
		m[connSeq] = e

		if l.Len() > MaxRecordedConnectionSequences {
			e = l.Back()
			if e != nil {
				l.Remove(e)
				evictSeq := e.Value.(uint64)
				delete(m, evictSeq)
				db.connSeqs.Delete(evictSeq)
			}
		}
	}
}
