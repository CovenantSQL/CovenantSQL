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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	sqlite3 "github.com/CovenantSQL/go-sqlite3-encrypt"

	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
	xi "github.com/CovenantSQL/CovenantSQL/xenomint/interfaces"
)

// State defines a xenomint state which is bound to a underlying storage.
type State struct {
	sync.RWMutex
	strg    xi.Storage
	pool    *pool
	closed  bool
	nodeID  proto.NodeID
	current uint64 // current is the number of committed write queries
}

// NewState returns a new State bound to strg.
func NewState(nodeID proto.NodeID, strg xi.Storage) (s *State) {
	return &State{
		nodeID: nodeID,
		strg:   strg,
		pool:   newPool(),
	}
}

// SetSeq sets the number of committed write queries.
func (s *State) SetSeq(id uint64) {
	atomic.StoreUint64(&s.current, id)
}

func (s *State) getSeq() uint64 {
	return atomic.LoadUint64(&s.current)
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
		id             = s.getSeq()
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

// execute runs the queries of a write request in tx, which is open on conn. It starts with
// last_insert_rowid() and changes() at 0, because the requests that conn has run before are not the
// same on every miner. It ends with a savepoint, where full-text tables write their buffered terms.
// Without it they would do that at the commit, which comes after each request on some miners and after
// a whole block on others. Their shadow tables would differ, and writes after the reset of the next
// request could set both values again.
func execute(
	ctx context.Context, conn *sql.Conn, tx *sql.Tx, req *types.Request) (affectedRows, lastInsertID int64, err error,
) {
	if err = conn.Raw(func(c interface{}) error {
		c.(*sqlite3.SQLiteConn).ResetChanges()
		return nil
	}); err != nil {
		return
	}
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

// executeRequest runs a write request as one transaction, so that a request which fails
// changes neither the database nor the sequence, on any miner.
func (s *State) executeRequest(
	ctx context.Context, req *types.Request) (affectedRows, lastInsertID int64, err error,
) {
	conn, err := s.strg.Writer().Conn(ctx)
	if err != nil {
		return
	}
	defer func() {
		_ = conn.Close()
	}()
	// ctx only cancels the queries. If it canceled the transaction too, that would close conn at any time.
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if affectedRows, lastInsertID, err = execute(ctx, conn, tx, req); err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		return
	}
	s.SetSeq(s.getSeq() + uint64(len(req.Payload.Queries)))
	return
}

func (s *State) write(
	ctx context.Context, req *types.Request, isLeader bool) (ref *QueryTracker, resp *types.Response, err error,
) {
	var (
		lastSeq           uint64
		query             = &QueryTracker{Req: req}
		totalAffectedRows int64
		lastInsertID      int64
		start             = time.Now()

		lockAcquired, writeDone, enqueued, lockReleased, respBuilt time.Duration
	)

	defer func() {
		var fields = log.Fields{}
		fields["lastSeq"] = lastSeq
		fields["1#lockAcquired"] = float64(lockAcquired.Nanoseconds()) / 1000
		if writeDone > 0 {
			fields["2#writeDone"] = float64((writeDone - lockAcquired).Nanoseconds()) / 1000
		}
		if enqueued > 0 {
			fields["3#enqueued"] = float64((enqueued - writeDone).Nanoseconds()) / 1000
		}
		if lockReleased > 0 {
			fields["4#lockReleased"] = float64((lockReleased - enqueued).Nanoseconds()) / 1000
		}
		if respBuilt > 0 {
			fields["5#respBuilt"] = float64((respBuilt - lockReleased).Nanoseconds()) / 1000
		}
		log.WithFields(fields).Debug("Write duration stat (us)")
		if ctx.Err() != nil {
			log.WithError(err).WithField("req", req).Warning("write query canceled")
		}
	}()

	if err = func() (err error) {
		s.Lock()
		lockAcquired = time.Since(start)
		defer func() {
			s.Unlock()
			lockReleased = time.Since(start)
		}()
		lastSeq = s.getSeq()
		if totalAffectedRows, lastInsertID, err = s.executeRequest(ctx, req); err != nil {
			s.pool.setFailed(req)
			return
		}
		writeDone = time.Since(start)
		if isLeader {
			s.pool.enqueue(query)
		}
		enqueued = time.Since(start)
		return
	}(); err != nil {
		return
	}
	// Build query response
	ref = query
	resp = &types.Response{
		Header: types.SignedResponseHeader{
			ResponseHeader: types.ResponseHeader{
				Request:      req.Header.RequestHeader,
				RequestHash:  req.Header.Hash(),
				NodeID:       s.nodeID,
				Timestamp:    s.getLocalTime(),
				RowCount:     0,
				LogOffset:    lastSeq,
				AffectedRows: totalAffectedRows,
				LastInsertID: lastInsertID,
			},
		},
	}
	respBuilt = time.Since(start)
	return
}

// ReplayBlock replays the writes of block and skips those that this miner has already executed.
// The block is one transaction, so a block that is refused leaves the database as it was.
func (s *State) ReplayBlock(block *types.Block) (err error) {
	s.Lock()
	defer s.Unlock()
	var (
		ctx = context.Background()
		seq = s.getSeq()
	)
	conn, err := s.strg.Writer().Conn(ctx)
	if err != nil {
		return
	}
	defer func() {
		_ = conn.Close()
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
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
		if _, _, err = execute(ctx, conn, tx, q.Request); err != nil {
			err = fmt.Errorf("replay block at %d: %w", i, err)
			return
		}
		seq += uint64(len(q.Request.Payload.Queries))
	}
	if err = tx.Commit(); err != nil {
		return
	}
	// Remove duplicate failed queries from local pool
	for _, r := range block.FailedReqs {
		s.pool.removeFailed(r)
	}
	s.SetSeq(seq)
	return
}

// CommitEx returns all the pooled queries and resets the pool.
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
	queries = s.pool.queries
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

// Query does the query(ies) in req, pools the request and persists any change to
// the underlying storage.
func (s *State) Query(req *types.Request, isLeader bool) (ref *QueryTracker, resp *types.Response, err error) {
	return s.QueryWithContext(context.Background(), req, isLeader)
}

// QueryWithContext does the query(ies) in req, pools the request and persists any change to
// the underlying storage.
func (s *State) QueryWithContext(
	ctx context.Context, req *types.Request, isLeader bool) (ref *QueryTracker, resp *types.Response, err error,
) {
	switch req.Header.QueryType {
	case types.ReadQuery:
		return s.readTx(ctx, req)
	case types.WriteQuery:
		return s.write(ctx, req, isLeader)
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
		tc = atomic.LoadInt32(&p.trackerCount)
	)
	log.WithFields(log.Fields{
		"database_id":               id,
		"pooled_fail_request_count": fc,
		"pooled_query_tracker":      tc,
	}).Info("xeno pool stats")
}
