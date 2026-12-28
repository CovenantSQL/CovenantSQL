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

package xenomint

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	sqlite3 "github.com/CovenantSQL/go-sqlite3-encrypt"

	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
	xi "github.com/CovenantSQL/CovenantSQL/xenomint/interfaces"
	xs "github.com/CovenantSQL/CovenantSQL/xenomint/sqlite"
)

// State defines a xenomint state which is bound to a underlying storage.
type State struct {
	sync.RWMutex
	strg    xi.Storage
	keep    func(*types.Request, *types.Response) error
	pool    *pool
	closed  bool
	nodeID  proto.NodeID
	current uint64 // current is the number of committed write queries
	failed  atomic.Bool
}

// NewState returns a new State bound to strg, which goes on with the sequence that strg has stored.
//
// A write that this miner accepts from a client goes to keep right before its commit. The function has
// to complete the response, and to store both until a block has them: a kill or a stop in between must
// not lose them. If the commit fails because of the queries, it gets another write with the same offset.
// A State that does not accept writes needs no keep.
func NewState(
	nodeID proto.NodeID, strg xi.Storage, keep func(*types.Request, *types.Response) error) (s *State,
) {
	return &State{
		nodeID: nodeID,
		strg:   strg,
		keep:   keep,
		pool:   newPool(),

		current: strg.Seq(),
	}
}

// commit commits tx together with the sequence after it, so that both survive a kill or neither.
func (s *State) commit(tx *sql.Tx, seq uint64) (err error) {
	if err = xs.StoreSeq(tx, s.Seq(), seq); err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		return
	}
	atomic.StoreUint64(&s.current, seq)
	return
}

// Seq returns the sequence, the number of write queries that are committed. It is the offset of the next
// one.
func (s *State) Seq() uint64 {
	return atomic.LoadUint64(&s.current)
}

// Failed tells whether this miner could not store a write that it had accepted from a client. Others may
// have executed it at its offset, so the State takes no other write. After a restart, the miner executes
// it from where it was kept or from the log of Kayak.
func (s *State) Failed() bool {
	return s.failed.Load()
}

// markStorageError marks err, from the execution or the commit of a request, as an ErrStorage if it comes
// from this miner and not from the queries. SQLite reports a full disk like a table without a free rowid,
// which a client can make, but the latter not at the commit.
func markStorageError(err error, committing bool) error {
	var e sqlite3.Error
	if errors.As(err, &e) {
		switch e.Code {
		case sqlite3.ErrIoErr, sqlite3.ErrBusy, sqlite3.ErrNomem, sqlite3.ErrCantOpen:
		case sqlite3.ErrFull:
			if !committing {
				return err
			}
		default:
			return err
		}
	} else if !committing {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStorage, err)
}

// Close closes the underlying storage.
func (s *State) Close() (err error) {
	s.Lock()
	defer s.Unlock()
	if s.closed {
		return
	}
	if err = s.strg.Close(); err != nil {
		return
	}
	s.closed = true
	return
}

func buildTypeNamesFromSQLColumnTypes(types []*sql.ColumnType) (names []string) {
	names = make([]string, len(types))
	for i, v := range types {
		names[i] = v.DatabaseTypeName()
	}
	return
}

func readSingle(
	ctx context.Context, tx *sql.Tx, q *types.Query,
) (
	names []string, types []string, data [][]interface{}, err error,
) {
	var (
		rows    *sql.Rows
		cols    []*sql.ColumnType
		pattern string
		args    []interface{}
	)

	if pattern, args, err = convertQueryAndBuildArgs(q.Pattern, q.Args); err != nil {
		return
	}
	if rows, err = tx.QueryContext(ctx, pattern, args...); err != nil {
		return
	}
	defer func() {
		_ = rows.Close()
	}()
	// Fetch column names and types
	if names, err = rows.Columns(); err != nil {
		return
	}
	if cols, err = rows.ColumnTypes(); err != nil {
		return
	}
	types = buildTypeNamesFromSQLColumnTypes(cols)
	// Scan data row by row
	data = make([][]interface{}, 0)
	for rows.Next() {
		var (
			row  = make([]interface{}, len(cols))
			dest = make([]interface{}, len(cols))
		)
		for i := range row {
			dest[i] = &row[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return
		}
		data = append(data, row)
	}
	err = rows.Err()
	return
}

func buildRowsFromNativeData(data [][]interface{}) (rows []types.ResponseRow) {
	rows = make([]types.ResponseRow, len(data))
	for i, v := range data {
		rows[i].Values = v
	}
	return
}

func (s *State) readTx(
	ctx context.Context, req *types.Request) (ref *QueryTracker, resp *types.Response, err error,
) {
	var (
		id             = s.Seq()
		ierr           error
		cnames, ctypes []string
		data           [][]interface{}
		tx             *sql.Tx
	)
	if tx, ierr = s.strg.Reader().Begin(); ierr != nil {
		err = fmt.Errorf("open tx failed: %w", ierr)
		return
	}
	defer func() {
		_ = tx.Rollback()
	}()

	defer func() {
		if ctx.Err() != nil {
			log.WithError(ctx.Err()).WithFields(log.Fields{
				"req": req,
				"id":  id,
			}).Warning("read query canceled")
		}
	}()

	for i, v := range req.Payload.Queries {
		if cnames, ctypes, data, ierr = readSingle(ctx, tx, &v); ierr != nil {
			err = fmt.Errorf("query at #%d failed: %w", i, ierr)
			// Add to failed pool list
			s.Lock()
			s.pool.setFailed(req)
			s.Unlock()
			return
		}
	}
	// Build query response
	ref = &QueryTracker{Req: req}
	s.Lock()
	s.pool.enqueueRead(ref)
	s.Unlock()
	resp = &types.Response{
		Header: types.SignedResponseHeader{
			ResponseHeader: types.ResponseHeader{
				Request:     req.Header.RequestHeader,
				RequestHash: req.Header.Hash(),
				NodeID:      s.nodeID,
				Timestamp:   s.getLocalTime(),
				RowCount:    uint64(len(data)),
				LogOffset:   id,
			},
		},
		Payload: types.ResponsePayload{
			Columns:   cnames,
			DeclTypes: ctypes,
			Rows:      buildRowsFromNativeData(data),
		},
	}
	return
}

// execute runs the queries of a write request in tx. It ends with a savepoint, where full-text
// tables write their buffered terms. Without it they would do that at the commit, which comes after
// each request on some miners and after a whole block on others, and their shadow tables and
// last_insert_rowid() would differ.
func execute(ctx context.Context, tx *sql.Tx, req *types.Request) (affectedRows, lastInsertID int64, err error) {
	for i, q := range req.Payload.Queries {
		var (
			pattern string
			args    []interface{}
			res     sql.Result
		)
		if pattern, args, err = convertQueryAndBuildArgs(q.Pattern, q.Args); err == nil {
			res, err = tx.ExecContext(ctx, pattern, args...)
		}
		if err != nil {
			err = fmt.Errorf("execute at #%d failed: %w", i, err)
			return
		}
		curAffectedRows, _ := res.RowsAffected()
		affectedRows += curAffectedRows
		lastInsertID, _ = res.LastInsertId()
	}
	if _, err = tx.ExecContext(ctx, `SAVEPOINT "request"`); err != nil {
		return
	}
	_, err = tx.ExecContext(ctx, `RELEASE "request"`)
	return
}

// write executes a write request as one transaction, so that a request which fails changes neither
// the database nor the sequence, on any miner. The caller holds the lock.
func (s *State) write(
	ctx context.Context, req *types.Request, isLeader bool) (resp *types.Response, err error,
) {
	var (
		tx                         *sql.Tx
		lastSeq                    = s.Seq()
		affectedRows, lastInsertID int64
		start                      = time.Now()

		executed, kept, committed time.Duration
	)

	if s.Failed() {
		err = fmt.Errorf("%w at an earlier write", ErrStorage)
		return
	}
	defer func() {
		var fields = log.Fields{}
		fields["lastSeq"] = lastSeq
		if executed > 0 {
			fields["1#executed"] = float64(executed.Nanoseconds()) / 1000
		}
		if kept > 0 {
			fields["2#kept"] = float64((kept - executed).Nanoseconds()) / 1000
		}
		if committed > 0 {
			fields["3#committed"] = float64((committed - kept).Nanoseconds()) / 1000
		}
		log.WithFields(fields).Debug("Write duration stat (us)")
		if ctx.Err() != nil {
			log.WithError(err).WithField("req", req).Warning("write query canceled")
		}
		if err != nil {
			resp = nil
			if !errors.Is(err, ErrStorage) {
				s.pool.setFailed(req)
			} else if isLeader { // a follower gets the write from the next block
				s.failed.Store(true)
				log.WithError(err).WithFields(log.Fields{
					"db":     req.Header.DatabaseID,
					"offset": lastSeq,
				}).Error("could not store a write: the database refuses all queries until this miner restarts")
			}
		}
	}()

	// ctx only cancels the execution: once a write is kept, it has to be committed
	if tx, err = s.strg.Writer().Begin(); err != nil {
		err = markStorageError(err, true)
		return
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if affectedRows, lastInsertID, err = execute(ctx, tx, req); err != nil {
		err = markStorageError(err, false)
		return
	}
	executed = time.Since(start)
	// Build query response
	resp = &types.Response{
		Header: types.SignedResponseHeader{
			ResponseHeader: types.ResponseHeader{
				Request:      req.Header.RequestHeader,
				RequestHash:  req.Header.Hash(),
				NodeID:       s.nodeID,
				Timestamp:    s.getLocalTime(),
				RowCount:     0,
				LogOffset:    lastSeq,
				AffectedRows: affectedRows,
				LastInsertID: lastInsertID,
			},
		},
	}
	if isLeader && s.keep != nil {
		if err = s.keep(req, resp); err != nil {
			err = markStorageError(err, true)
			return
		}
	}
	kept = time.Since(start)
	if err = s.commit(tx, lastSeq+uint64(len(req.Payload.Queries))); err != nil {
		err = markStorageError(err, true)
		return
	}
	committed = time.Since(start)
	return
}

// WriteAt executes a write request that got its offset before, which must be the next one.
func (s *State) WriteAt(req *types.Request, offset uint64, isLeader bool) (resp *types.Response, err error) {
	s.Lock()
	defer s.Unlock()
	if seq := s.Seq(); offset != seq {
		err = fmt.Errorf("offset %d instead of %d: %w", offset, seq, ErrInvalidOffset)
		return
	}
	return s.write(context.Background(), req, isLeader)
}

// ReplayBlock replays the writes of block and skips those that this miner has already executed.
// The block is one transaction, so a block that is refused leaves the database as it was.
func (s *State) ReplayBlock(block *types.Block) (err error) {
	s.Lock()
	defer s.Unlock()
	var (
		tx  *sql.Tx
		seq = s.Seq()
	)
	if tx, err = s.strg.Writer().Begin(); err != nil {
		return
	}
	defer func() {
		_ = tx.Rollback()
	}()
	for i, q := range block.QueryTxs {
		if q.Request.Header.QueryType == types.ReadQuery {
			continue
		}
		if q.Response.ResponseHeader.LogOffset > seq {
			err = ErrMissingParent
			return
		}
		// Skip a write that this miner has already executed
		if q.Response.ResponseHeader.LogOffset < seq {
			// TODO(), recover logic after sqlchain forks by multiple write point
			continue
		}
		// Replay query
		if q.Request.Header.QueryType != types.WriteQuery {
			err = fmt.Errorf("replay block at %d: %w", i, ErrInvalidRequest)
			return
		}
		if _, _, err = execute(context.Background(), tx, q.Request); err != nil {
			err = fmt.Errorf("replay block at %d: %w", i, err)
			return
		}
		seq += uint64(len(q.Request.Payload.Queries))
	}
	if err = s.commit(tx, seq); err != nil {
		return
	}
	// Remove duplicate failed queries from local pool
	for _, r := range block.FailedReqs {
		s.pool.removeFailed(r)
	}
	return
}

// CommitEx returns the failed requests and the reads in the pool, and resets it.
func (s *State) CommitEx() (failed []*types.Request, queries []*QueryTracker) {
	var (
		start = time.Now()

		lockAcquired, poolCleaned, lockReleased time.Duration
	)

	defer func() {
		var fields = log.Fields{}
		fields["1#lockAcquired"] = float64(lockAcquired.Nanoseconds()) / 1000
		if poolCleaned > 0 {
			fields["2#poolCleaned"] = float64((poolCleaned - lockAcquired).Nanoseconds()) / 1000
		}
		if lockReleased > 0 {
			fields["3#lockReleased"] = float64((lockReleased - poolCleaned).Nanoseconds()) / 1000
		}
		log.WithFields(fields).Debug("Commit duration stat (us)")
	}()

	s.Lock()
	lockAcquired = time.Since(start)
	defer func() {
		s.Unlock()
		lockReleased = time.Since(start)
	}()
	// Return pooled items and reset
	failed = s.pool.failedList()
	for _, v := range s.pool.reads {
		queries = append(queries, v)
	}
	s.pool = newPool()
	poolCleaned = time.Since(start)
	return
}

func (s *State) getLocalTime() time.Time {
	return time.Now().UTC()
}

// Query is QueryWithContext without a context.
func (s *State) Query(req *types.Request, isLeader bool) (ref *QueryTracker, resp *types.Response, err error) {
	return s.QueryWithContext(context.Background(), req, isLeader)
}

// QueryWithContext does the query(ies) in req. It pools a read, and the caller has to complete its
// tracker. A write has no tracker, and its change is persisted.
func (s *State) QueryWithContext(
	ctx context.Context, req *types.Request, isLeader bool) (ref *QueryTracker, resp *types.Response, err error,
) {
	switch req.Header.QueryType {
	case types.ReadQuery:
		return s.readTx(ctx, req)
	case types.WriteQuery:
		s.Lock()
		defer s.Unlock()
		resp, err = s.write(ctx, req, isLeader)
	default:
		err = ErrInvalidRequest
	}
	return
}

// Stat prints the statistic message of the State object.
func (s *State) Stat(id proto.DatabaseID) {
	var (
		p = func() *pool {
			s.RLock()
			defer s.RUnlock()
			return s.pool
		}()
		fc = atomic.LoadInt32(&p.failedRequestCount)
	)
	log.WithFields(log.Fields{
		"database_id":               id,
		"pooled_fail_request_count": fc,
	}).Info("xeno pool stats")
}
