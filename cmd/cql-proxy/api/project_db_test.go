/*
 * Copyright 2026 The CovenantSQL Authors.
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

package api

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-gorp/gorp/v3"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
)

// signedNode is the block producer and the miner of projects without data. It
// has the public key of each project and accepts a query if the key belongs to
// its database, and its argument, if any, is the ID of that database. It reports
// the query "hang" on hanging and answers it when released.
type signedNode struct {
	keys              map[proto.DatabaseID]*asymmetric.PublicKey
	hanging, released chan struct{}
}

func (signedNode) QuerySQLChainProfile(
	_ *types.QuerySQLChainProfileReq, resp *types.QuerySQLChainProfileResp) error {
	resp.Profile.Miners = []*types.MinerInfo{{NodeID: conf.GConf.ThisNodeID}}
	return nil
}

func (n signedNode) Query(req *types.Request, _ *types.Response) error {
	id := req.Header.DatabaseID
	if key := n.keys[id]; key == nil || !key.IsEqual(req.Header.Signee) {
		return errors.New("signed with the key of another project")
	}
	if args := req.Payload.Queries[0].Args; len(args) > 0 && args[0].Value != string(id) {
		return errors.New("sent to the database of another project")
	}
	if req.Payload.Queries[0].Pattern == "hang" {
		close(n.hanging)
		<-n.released
	}
	return nil
}

func (signedNode) Ack(*types.Ack, *types.AckResponse) error { return nil }

func TestProjectDB(t *testing.T) {
	var (
		ids  = []proto.DatabaseID{proto.DatabaseID(strings.Repeat("0", 64)), proto.DatabaseID(strings.Repeat("1", 64))}
		keys = map[proto.DatabaseID]*asymmetric.PrivateKey{}
		node = signedNode{
			keys:     map[proto.DatabaseID]*asymmetric.PublicKey{},
			hanging:  make(chan struct{}),
			released: make(chan struct{}),
		}
	)
	for _, id := range ids {
		var err error
		if keys[id], node.keys[id], err = asymmetric.GenSecp256k1KeyPair(); err != nil {
			t.Fatal(err)
		}
	}
	if err := startNode(t, node); err != nil {
		t.Fatal(err)
	}

	Convey("Opening a project database for each request leaves nothing open", t, func() {
		open := func() {
			_, err := initProjectDB(ids[0], keys[ids[0]])
			So(err, ShouldBeNil)
		}

		open() // starts the connections to the node, which stay
		const requests = 50
		before := runtime.NumGoroutine()
		for i := 0; i < requests; i++ {
			open()
		}
		// a closed stream ends its goroutines a moment later
		left := func() int { return runtime.NumGoroutine() - before }
		for i := 0; i < 100 && left() >= requests/2; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		So(left(), ShouldBeLessThan, requests/2)
	})

	Convey("Queries of two projects carry their own database and key", t, func() {
		dbs := map[proto.DatabaseID]*gorp.DbMap{}
		for _, id := range ids {
			db, err := initProjectDB(id, keys[id])
			So(err, ShouldBeNil)
			dbs[id] = db
		}
		query := func(id proto.DatabaseID) error {
			_, err := dbs[id].Exec(`DELETE FROM "t" WHERE "id" = ?`, id)
			_, readErr := dbs[id].SelectStr(`SELECT "a" FROM "t" WHERE "id" = ?`, id)
			return errors.Join(err, readErr)
		}

		for i := 0; i < 3; i++ {
			for _, id := range ids {
				So(query(id), ShouldBeNil)
			}
		}

		var wg sync.WaitGroup
		errs := make([]error, 100)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = query(ids[i%len(ids)])
			}()
		}
		wg.Wait()
		So(errors.Join(errs...), ShouldBeNil)

		// a query that hangs does not hold up the result of another project
		result, err := dbs[ids[0]].Exec("DELETE")
		So(err, ShouldBeNil)
		hung, read := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := dbs[ids[1]].Exec("hang")
			hung <- err
		}()
		<-node.hanging
		go func() {
			_, err := result.RowsAffected()
			read <- err
		}()
		select {
		case err = <-read:
		case <-time.After(5 * time.Second):
			err = errors.New("waits for the query of another project")
		}
		close(node.released)
		So(err, ShouldBeNil)
		So(<-hung, ShouldBeNil)
	})
}
