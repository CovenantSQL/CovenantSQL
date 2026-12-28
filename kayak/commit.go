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
	"runtime/trace"
	"sync/atomic"

	kt "github.com/CovenantSQL/CovenantSQL/kayak/types"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
	"github.com/CovenantSQL/CovenantSQL/utils/timer"
)

func (r *Runtime) leaderCommitResult(ctx context.Context, tm *timer.Timer, reqPayload interface{}, prepareLog *kt.Log) (res *commitFuture) {
	defer trace.StartRegion(ctx, "leaderCommitResult").End()

	// decode log and send to commit channel to process
	res = newCommitFuture()

	if prepareLog == nil {
		res.Set(&commitResult{err: fmt.Errorf("nil prepare log in commit: %w", kt.ErrInvalidLog)})
		return
	}

	// decode prepare log
	req := &commitReq{
		ctx:    ctx,
		data:   reqPayload,
		index:  prepareLog.Index,
		result: res,
		tm:     tm,
	}

	select {
	case <-ctx.Done():
		res = nil
	case r.commitCh <- req:
	}

	return
}

func (r *Runtime) followerCommitResult(ctx context.Context, tm *timer.Timer, commitLog *kt.Log, prepareLog *kt.Log, lastCommit uint64) (res *commitFuture) {
	defer trace.StartRegion(ctx, "followerCommitResult").End()

	// decode log and send to commit channel to process
	res = newCommitFuture()

	if prepareLog == nil {
		res.Set(&commitResult{err: fmt.Errorf("nil prepare log in commit: %w", kt.ErrInvalidLog)})
		return
	}

	myLastCommit := atomic.LoadUint64(&r.lastCommit)

	// check committed index
	if lastCommit < myLastCommit {
		// leader pushed a early index before commit
		log.WithFields(log.Fields{
			"head":     myLastCommit,
			"supplied": lastCommit,
		}).Warning("invalid last commit log")
		res.Set(&commitResult{err: fmt.Errorf("invalid last commit log index: %w", kt.ErrInvalidLog)})
		return
	}

	offset, err := r.commitOffset(commitLog)
	if err != nil {
		res.Set(&commitResult{err: err})
		return
	}

	// decode prepare log
	var logReq interface{}
	if logReq, err = r.doDecodePayload(ctx, prepareLog.Data); err != nil {
		res.Set(&commitResult{err: fmt.Errorf("decode log payload failed: %w", err)})
		return
	}

	tm.Add("decode_payload")

	req := &commitReq{
		ctx:        ctx,
		data:       logReq,
		index:      prepareLog.Index,
		lastCommit: lastCommit,
		offset:     offset,
		result:     res,
		log:        commitLog,
		tm:         tm,
	}

	select {
	case <-ctx.Done():
	case r.commitCh <- req:
	}

	return
}

func (r *Runtime) commitCycle() {
	for {
		var cReq *commitReq

		select {
		case <-r.stopCh:
			return
		case cReq = <-r.commitCh:
		}

		if cReq != nil {
			r.doCommitCycle(cReq)
		}
	}
}

func (r *Runtime) leaderDoCommit(req *commitReq) {
	if req.log != nil {
		// mis-use follower commit for leader
		log.Fatal("INVALID EXISTING LOG FOR LEADER COMMIT")
		return
	}

	req.tm.Add("queue")

	// create leader log
	var (
		l      *kt.Log
		offset = r.sh.Seq()
		cr     = &commitResult{}
		err    error
	)

	// Execute the request before there is a commit log. If it fails here, for whatever reason, the followers
	// must not get it from the log, because the next request gets its offset. After a kill in between, the
	// next start writes the log.
	// Not wrapping underlying handler commit error.
	cr.result, cr.err = r.doCommit(req.ctx, req.data, offset, true)

	req.tm.Add("db_write")

	if cr.err != nil {
		r.doLeaderRollback(req.ctx, req.tm, req.index)
		req.result.Set(cr)
		return
	}

	if l, err = r.leaderLogCommit(req.ctx, req.index, offset); err != nil {
		// serve error, leader could not write log
		return
	}

	req.tm.Add("write_wal")

	// send commit
	cr.rpc = r.applyRPC(l, r.minCommitFollowers)
	cr.index = l.Index

	// TODO(): text log for rpc errors

	// TODO(): mark uncommitted nodes and remove from peers

	req.result.Set(cr)

	req.tm.Add("send_follower_commit")

	return
}

// leaderLogCommit writes the commit log of a request that this leader has executed at offset.
func (r *Runtime) leaderLogCommit(ctx context.Context, prepareIndex, offset uint64) (l *kt.Log, err error) {
	var data []byte
	for _, n := range []uint64{prepareIndex, atomic.LoadUint64(&r.lastCommit), offset} {
		data = append(data, r.uint64ToBytes(n)...)
	}
	if l, err = r.newLog(ctx, kt.LogCommit, data); err != nil {
		return
	}
	// mark last commit
	atomic.StoreUint64(&r.lastCommit, l.Index)
	return
}

func (r *Runtime) followerDoCommit(req *commitReq) {
	if req.log == nil {
		log.Fatal("NO LOG FOR FOLLOWER COMMIT")
		return
	}

	waitCommitTask := trace.StartRegion(req.ctx, "waitForLastCommit")

	// check for last commit availability
	myLastCommit := atomic.LoadUint64(&r.lastCommit)
	if req.lastCommit != myLastCommit {
		// TODO(): need counter for retries, infinite commit re-order would cause troubles
		go func(req *commitReq) {
			_, _ = r.waitForLog(req.ctx, req.lastCommit)
			r.commitCh <- req
		}(req)
		waitCommitTask.End()
		return
	}

	waitCommitTask.End()
	req.tm.Add("queue")

	defer trace.StartRegion(req.ctx, "commitCycle").End()

	var err error

	// write log first
	if err = r.writeWAL(req.ctx, req.log); err != nil {
		return
	}

	req.tm.Add("write_wal")

	// do commit, not wrapping underlying handler commit error. It fails if a block has brought the
	// request already, or if the block has yet to bring one before it.
	_, storageErr := r.doCommit(req.ctx, req.data, req.offset, false)

	req.tm.Add("db_write")

	// mark last commit
	atomic.StoreUint64(&r.lastCommit, req.log.Index)

	req.result.Set(&commitResult{
		err:        err,
		storageErr: storageErr,
	})

	return
}

func (r *Runtime) getPrepareLog(ctx context.Context, l *kt.Log) (lastCommitIndex uint64, pl *kt.Log, err error) {
	defer trace.StartRegion(ctx, "getPrepareLog").End()

	var prepareIndex uint64

	// decode prepare index
	if prepareIndex, err = r.bytesToUint64(l.Data); err != nil {
		err = fmt.Errorf("log does not contain valid prepare index: %w", err)
		return
	}

	if pl, err = r.waitForLog(ctx, prepareIndex); err != nil {
		err = fmt.Errorf("wait for prepare log failed: %w", err)
		return
	}

	// decode commit index
	if len(l.Data) >= 16 {
		lastCommitIndex, _ = r.bytesToUint64(l.Data[8:])

		if _, err = r.waitForLog(ctx, lastCommitIndex); err != nil {
			err = fmt.Errorf("wait for last commit log failed: %w", err)
			return
		}
	}

	return
}

// commitOffset returns the offset of the request in a commit log.
func (r *Runtime) commitOffset(l *kt.Log) (offset uint64, err error) {
	if len(l.Data) < 24 {
		err = fmt.Errorf("commit log does not contain an offset: %w", kt.ErrInvalidLog)
		return
	}
	return r.bytesToUint64(l.Data[16:])
}

func (r *Runtime) doCommitCycle(req *commitReq) {
	r.peersLock.RLock()
	defer r.peersLock.RUnlock()

	if r.role == proto.Leader {
		defer trace.StartRegion(req.ctx, "commitCycle").End()
		r.leaderDoCommit(req)
	} else {
		r.followerDoCommit(req)
	}
}
