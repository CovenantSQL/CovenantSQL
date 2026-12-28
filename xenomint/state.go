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
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
	keep    func(*types.Request, *types.Response) (drop func() error, err error)
	pool    *pool
	closed  bool
	nodeID  proto.NodeID
	current uint64 // current is the number of committed write queries
	// early has the writes in the order of their offsets that this miner cannot execute yet
	early []earlyWrite
}

// maxEarly limits the writes that a follower keeps too early. A block brings the oldest ones, so the others only
// have to last from the creation of the block until its arrival.
const maxEarly = 1 << 16

type earlyWrite struct {
	offset uint64
	req    *types.Request
	keep   bool // the leader keeps it when it runs, because it has not done so before
}

// NewState returns a new State bound to strg, which goes on with the sequence that strg has stored.
//
// A write that this miner accepts from a client goes to keep right before its commit. The function has
// to complete the response, and to store both until a block has them: a kill or a stop in between must
// not lose them. If the commit fails, the function that keep returns has to remove them for good,
// because the next write gets the same offset. Only the State of a leader has a keep.
func NewState(
	nodeID proto.NodeID, strg xi.Storage,
	keep func(*types.Request, *types.Response) (drop func() error, err error)) (s *State,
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

	if pattern, args, _, err = convertQueryAndBuildArgs(q.Pattern, q.Args); err != nil {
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

// execute runs the queries of a write request in tx, which is open on conn. What conn knows from the
// requests before is not the same on every miner. So the request starts with last_insert_rowid() and
// changes() at 0, and conn forgets the schema before and after a request with DDL: a full-text table reads
// parts of the schema only when a connection opens it, so conn could know an older state of it than the
// connection of a miner that has opened its database again since.
//
// The request ends with a savepoint, where full-text tables write their buffered terms. Without it they
// would do that at the commit, which comes after each request on some miners and after a whole block on
// others. Their shadow tables would differ, and writes after the reset of the next request could set
// both values again. A request whose terms cannot be written would also fail only after the leader has
// kept it.
func execute(
	ctx context.Context, conn *sql.Conn, tx *sql.Tx, req *types.Request) (affectedRows, lastInsertID int64, err error,
) {
	var (
		patterns = make([]string, len(req.Payload.Queries))
		args     = make([][]interface{}, len(req.Payload.Queries))
		hasDDL   bool
	)
	for i, q := range req.Payload.Queries {
		var ddl bool
		if patterns[i], args[i], ddl, err = convertQueryAndBuildArgs(q.Pattern, q.Args); err != nil {
			err = fmt.Errorf("execute at #%d failed: %w", i, err)
			return
		}
		hasDDL = hasDDL || ddl
	}
	resetSchema := func() error {
		if !hasDDL {
			return nil
		}
		return conn.Raw(func(c interface{}) error { return c.(*sqlite3.SQLiteConn).ResetSchema() })
	}
	if err = resetSchema(); err != nil {
		return
	}
	if err = conn.Raw(func(c interface{}) error {
		c.(*sqlite3.SQLiteConn).ResetChanges()
		return nil
	}); err != nil {
		return
	}
	for i, pattern := range patterns {
		var res sql.Result
		if res, err = tx.ExecContext(ctx, pattern, args[i]...); err != nil {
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
	if _, err = tx.ExecContext(ctx, `RELEASE "request"`); err != nil {
		return
	}
	err = resetSchema()
	return
}

// write executes a write request as one transaction, so that a request which fails changes neither
// the database nor the sequence, on any miner. The caller holds the lock.
func (s *State) write(
	ctx context.Context, req *types.Request, isLeader bool) (resp *types.Response, err error,
) {
	var (
		lastSeq                    = s.Seq()
		affectedRows, lastInsertID int64
		start                      = time.Now()

		executed, kept, committed time.Duration

		drop = func() error { return nil }
	)

	if len(req.Payload.Queries) == 0 {
		err = ErrInvalidRequest // it would have no offset of its own, so no block could have it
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
		}
	}()

	// ctx only cancels the queries. If it canceled the transaction too, that would close conn at any time,
	// and a write that is kept has to be committed.
	conn, err := s.strg.Writer().Conn(context.Background())
	if err != nil {
		return
	}
	defer func() {
		_ = conn.Close()
	}()
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if affectedRows, lastInsertID, err = execute(ctx, conn, tx, req); err != nil {
		// Only here: a write that comes from the leader has not failed there, and one that cannot be kept or
		// committed has not failed by itself
		if isLeader {
			s.pool.setFailed(req)
		}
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
		if drop, err = s.keep(req, resp); err != nil {
			return
		}
	}
	kept = time.Since(start)
	if err = s.commit(tx, lastSeq+uint64(len(req.Payload.Queries))); err != nil {
		err = errors.Join(err, drop())
		return
	}
	committed = time.Since(start)
	return
}

// End returns the offset after the last write that this miner has, also if it cannot execute it yet.
func (s *State) End() uint64 {
	s.RLock()
	defer s.RUnlock()
	if n := len(s.early); n > 0 {
		return s.early[n-1].offset + uint64(len(s.early[n-1].req.Payload.Queries))
	}
	return s.Seq()
}

// WriteAt executes a write request that got its offset before. If this miner lacks a write before it, it
// executes it once it has that one, from a block for example. On the leader, this happens only at the start.
// The leader passes keep, unless it has kept the write before: then its first response has to stay.
func (s *State) WriteAt(req *types.Request, offset uint64, keep bool) (resp *types.Response, err error) {
	if req.Header.QueryType != types.WriteQuery {
		err = ErrInvalidRequest
		return
	}
	s.Lock()
	defer s.Unlock()
	seq := s.Seq()
	i, found := slices.BinarySearchFunc(s.early, offset, func(w earlyWrite, offset uint64) int {
		return cmp.Compare(w.offset, offset)
	})
	if found && s.early[i].req.Header.Hash() == req.Header.Hash() {
		keep = s.early[i].keep // Kayak has a write that the leader has kept before
	}
	if keep && offset == seq {
		if resp, err = s.write(context.Background(), req, keep); err == nil {
			_ = s.writeEarly()
		}
		return
	}
	if keep && offset < seq {
		err = fmt.Errorf("offset %d instead of %d: %w", offset, seq, ErrInvalidOffset)
		return
	}
	if w := (earlyWrite{offset, req, keep}); found {
		s.early[i] = w // an older one with this offset does not run
	} else {
		s.early = slices.Insert(s.early, i, w)
	}
	// The leader needs all of them, because it must not give their offsets to others
	if s.keep == nil && len(s.early) > maxEarly {
		s.dropEarly()
	}
	err = s.writeEarly()
	return
}

// RunEarly executes the early writes up to the first one that this miner lacks, and fails if one of them does.
func (s *State) RunEarly() error {
	s.Lock()
	defer s.Unlock()
	return s.writeEarly()
}

// writeEarly executes the early writes up to the first one that this miner lacks. One that fails stays,
// because the leader has executed it. The caller holds the lock.
func (s *State) writeEarly() (err error) {
	for len(s.early) > 0 {
		w, seq := s.early[0], s.Seq()
		if w.offset > seq {
			return
		}
		if w.offset == seq { // else a block has brought it
			if _, err = s.write(context.Background(), w.req, w.keep); err != nil {
				s.pool.removeFailed(w.req) // it has succeeded for its client, and runs again
				log.WithField("offset", seq).WithError(err).Warning("write of the leader failed, try again with the next")
				return
			}
		}
		s.dropEarly()
	}
	return
}

// dropEarly drops the first early write. The array behind the list must not keep it in memory.
func (s *State) dropEarly() {
	s.early[0] = earlyWrite{}
	s.early = s.early[1:]
}

// ReplayBlock replays the writes of block and skips those that this miner has already executed.
// The block is one transaction, so a block that is refused leaves the database as it was.
func (s *State) ReplayBlock(block *types.Block) (err error) {
	s.Lock()
	defer s.Unlock()
	defer func() {
		if err == nil {
			_ = s.writeEarly() // after the connection is free again
		}
	}()
	var (
		ctx = context.Background()
		seq = s.Seq()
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
