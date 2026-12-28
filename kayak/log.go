/*
 * Copyright 2019 The CovenantSQL Authors.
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

package kayak

import (
	"context"
	"fmt"
	"io"
	"maps"
	"runtime/trace"
	"slices"

	kt "github.com/CovenantSQL/CovenantSQL/kayak/types"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

func (r *Runtime) newLog(ctx context.Context, logType kt.LogType, data []byte) (l *kt.Log, err error) {
	defer trace.StartRegion(ctx, "newWAL").End()

	// allocate index
	r.nextIndexLock.Lock()
	i := r.nextIndex
	r.nextIndex++
	r.nextIndexLock.Unlock()
	l = &kt.Log{
		LogHeader: kt.LogHeader{
			Index:    i,
			Type:     logType,
			Producer: r.nodeID,
		},
		Data: data,
	}

	// error write will be a fatal error, cause to node to fail fast
	if err = r.wal.Write(l); err != nil {
		log.Fatalf("WRITE LOG FAILED: %v", err)
	}

	return
}

func (r *Runtime) writeWAL(ctx context.Context, l *kt.Log) (err error) {
	defer trace.StartRegion(ctx, "writeWal").End()

	if err = r.wal.Write(l); err != nil {
		err = fmt.Errorf("write follower log failed: %w", err)
	}

	return
}

// finishCommit executes the request of a commit log if this node does not have it any more, or not yet.
func (r *Runtime) finishCommit(l, prepareLog *kt.Log) (err error) {
	var (
		ctx    = context.Background()
		offset uint64
		req    interface{}
	)
	if offset, err = r.commitOffset(l); err != nil || offset < r.sh.Seq() {
		return
	}
	if req, err = r.doDecodePayload(ctx, prepareLog.Data); err != nil {
		return
	}
	if _, err = r.doCommit(ctx, req, offset, r.role == proto.Leader); err != nil {
		err = fmt.Errorf("execute request %d again: %w", offset, err)
		if r.role != proto.Leader {
			// The next blocks bring what this node lacks. The leader has executed the request before, and
			// must not give its offset to another one.
			log.WithField("i", l.Index).WithError(err).Warning("request in wal failed")
			err = nil
		}
	}
	return
}

// finishPrepares writes the commit logs that a kill has kept from the requests which this leader had just
// executed. Without them, the followers would refuse all later requests, because each needs the one before.
func (r *Runtime) finishPrepares() (err error) {
	var (
		ctx      = context.Background()
		executed = make(map[uint64]uint64) // the index of the prepare log by the offset
	)
	for index := range r.pendingPrepares {
		var (
			l      *kt.Log
			req    interface{}
			offset uint64
			ok     bool
		)
		if l, err = r.wal.Get(index); err != nil {
			return
		}
		if req, err = r.doDecodePayload(ctx, l.Data); err != nil {
			return
		}
		if offset, ok, err = r.sh.OffsetOf(req); err != nil {
			return
		}
		if ok {
			executed[offset] = index
		}
	}
	for _, offset := range slices.Sorted(maps.Keys(executed)) {
		if _, err = r.leaderLogCommit(ctx, executed[offset], offset); err != nil {
			return
		}
		delete(r.pendingPrepares, executed[offset])
	}
	return
}

func (r *Runtime) readLogs() (err error) {
	// load logs, only called during init
	var l *kt.Log

	for {
		if l, err = r.wal.Read(); err != nil && err != io.EOF {
			err = fmt.Errorf("load previous logs in wal failed: %w", err)
			return
		} else if err == io.EOF {
			err = nil
			break
		}

		switch l.Type {
		case kt.LogPrepare:
			// record in pending prepares
			r.pendingPrepares[l.Index] = true
		case kt.LogCommit:
			// record last commit
			var lastCommit uint64
			var prepareLog *kt.Log
			if lastCommit, prepareLog, err = r.getPrepareLog(context.Background(), l); err != nil {
				err = fmt.Errorf("previous prepare does not exists, node need full recovery: %w", err)
				return
			}
			if lastCommit != r.lastCommit {
				err = fmt.Errorf("last commit record in wal mismatched (expected: %v, actual: %v): %w",
					r.lastCommit, lastCommit, kt.ErrInvalidLog)
				return
			}
			if !r.pendingPrepares[prepareLog.Index] {
				err = fmt.Errorf("previous prepare already committed/rollback: %w", kt.ErrInvalidLog)
				return
			}
			r.lastCommit = l.Index
			// resolve previous prepared
			delete(r.pendingPrepares, prepareLog.Index)
			if err = r.finishCommit(l, prepareLog); err != nil {
				return
			}
		case kt.LogRollback:
			var prepareLog *kt.Log
			if _, prepareLog, err = r.getPrepareLog(context.Background(), l); err != nil {
				err = fmt.Errorf("previous prepare does not exists, node need full recovery: %w", err)
				return
			}
			if !r.pendingPrepares[prepareLog.Index] {
				err = fmt.Errorf("previous prepare already committed/rollback: %w", kt.ErrInvalidLog)
				return
			}
			// resolve previous prepared
			delete(r.pendingPrepares, prepareLog.Index)
		default:
			err = fmt.Errorf("invalid log type: %v: %w", l.Type, kt.ErrInvalidLog)
			return
		}

		// record nextIndex
		r.updateNextIndex(context.Background(), l)
	}

	if r.role == proto.Leader {
		err = r.finishPrepares()
	}
	return
}
