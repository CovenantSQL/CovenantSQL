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
	"sync"
	"sync/atomic"

	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/types"
)

// QueryTracker defines an object to track query as a request - response pair.
type QueryTracker struct {
	sync.RWMutex
	Req  *types.Request
	Resp *types.Response
}

// UpdateResp updates response of the QueryTracker within locking scope.
func (q *QueryTracker) UpdateResp(resp *types.Response) {
	q.Lock()
	defer q.Unlock()
	q.Resp = resp
}

// Ready reports whether the query is ready for block producing. It is assumed that all objects
// should be ready shortly.
func (q *QueryTracker) Ready() bool {
	q.RLock()
	defer q.RUnlock()
	return q.Resp != nil
}

type pool struct {
	// Failed queries: hash => Request
	failed map[hash.Hash]*types.Request
	// Succeeded queries
	reads   map[hash.Hash]*QueryTracker
	queries []*QueryTracker
	// Atomic counters for stats
	failedRequestCount int32
	trackerCount       int32
}

func newPool() *pool {
	return &pool{
		failed:  make(map[hash.Hash]*types.Request),
		reads:   make(map[hash.Hash]*QueryTracker),
		queries: make([]*QueryTracker, 0),
	}
}

func (p *pool) enqueue(q *QueryTracker) {
	p.queries = append(p.queries, q)
	atomic.StoreInt32(&p.trackerCount, int32(len(p.queries)))
	return
}

func (p *pool) enqueueRead(q *QueryTracker) {
	// NOTE(leventeliu): this overwrites any request with a same hash
	p.reads[q.Req.Header.Hash()] = q
}

func (p *pool) setFailed(req *types.Request) {
	p.failed[req.Header.Hash()] = req
	atomic.StoreInt32(&p.failedRequestCount, int32(len(p.failed)))
}

func (p *pool) failedList() (reqs []*types.Request) {
	reqs = make([]*types.Request, 0, len(p.failed))
	for _, v := range p.failed {
		reqs = append(reqs, v)
	}
	return
}

func (p *pool) removeFailed(req *types.Request) {
	delete(p.failed, req.Header.Hash())
	atomic.StoreInt32(&p.failedRequestCount, int32(len(p.failed)))
}
