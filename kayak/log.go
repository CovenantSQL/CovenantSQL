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
	"runtime/trace"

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

// finishCommit executes the request of a commit log if this node stopped after it had written the log
// and before it had executed the request.
func (r *Runtime) finishCommit(l, prepareLog *kt.Log) (err error) {
	var (
		ctx    = context.Background()
		seq    = r.sh.Seq()
		offset uint64
		req    interface{}
	)
	if offset, err = r.commitOffset(l); err != nil || offset < seq {
		return
	}
	if offset > seq && r.role == proto.Leader {
		// The leader took this offset because it had executed the request before, and it must not give the
		// one of that to a new request. A follower gets what it lacks from the next blocks.
		return fmt.Errorf("request %d is not executed before %d: %w", seq, offset, kt.ErrInvalidLog)
	}
	if req, err = r.doDecodePayload(ctx, prepareLog.Data); err != nil {
		return
	}
	if _, commitErr := r.doCommit(ctx, req, offset, r.role == proto.Leader); commitErr != nil {
		// It may have failed before as well, and then the next request has the same offset
		log.WithField("i", l.Index).WithError(commitErr).Warning("request in wal failed")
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

	return
}
