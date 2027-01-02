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

package rpc

import (
	"context"
	"fmt"
	"net"
	"net/rpc"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

func benchCaller(b *testing.B, caller *Caller, remote proto.NodeID) {
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			err := caller.CallNode(remote, "Count.Add", &AddReq{Delta: 1}, &AddResp{})
			if err != nil {
				b.Error("call node failed: ", err)
			}
		}
	})
}

func benchPCaller(b *testing.B, caller *PersistentCaller) {
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			err := caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{})
			if err != nil {
				b.Error("call node failed: ", err)
			}
		}
	})
}

// closedClient is a pool with one client, whose caller is closed while the request is running.
type closedClient struct {
	Client
	caller *PersistentCaller
	calls  int
}

func (c *closedClient) Get(proto.NodeID) (Client, error)         { return c, nil }
func (c *closedClient) GetEx(proto.NodeID, bool) (Client, error) { return c, nil }
func (c *closedClient) Close() error                             { return nil }

func (c *closedClient) Call(string, interface{}, interface{}) error {
	c.calls++
	c.caller.Close()
	return rpc.ErrShutdown
}

func TestPersistentCallerClosed(t *testing.T) {
	Convey("A request that may have been sent is not sent again", t, func() {
		client := &closedClient{}
		client.caller = NewPersistentCallerWithPool(client, "")
		So(client.caller.Call("Count.Add", nil, nil), ShouldWrap, rpc.ErrShutdown)
		So(client.calls, ShouldEqual, 1)
	})
}

func TestPoolBrokenConnections(t *testing.T) {
	Convey("The pool does not give out connections that the server has closed", t, func() {
		const closed = 4
		conns := make(chan net.Conn, closed+1)
		nodes, stop, err := setupEnvironment(1, func(ctx context.Context, conn net.Conn) (net.Conn, error) {
			conns <- conn
			return AcceptNAConn(ctx, conn)
		})
		So(err, ShouldBeNil)
		defer stop()

		pool := &ClientPool{}
		defer func() { _ = pool.Close() }()
		var clients []*pooledClient
		for i := 0; i < closed+1; i++ {
			client, err := pool.Get(nodes[0].ID)
			So(err, ShouldBeNil)
			So(client.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}), ShouldBeNil)
			clients = append(clients, client.(*pooledClient))
		}
		for _, client := range clients {
			So(client.Close(), ShouldBeNil)
		}
		for _, client := range clients[:closed] {
			So((<-conns).Close(), ShouldBeNil)
			// wait until the client knows
			for client.Client.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}) != rpc.ErrShutdown {
				time.Sleep(time.Millisecond)
			}
		}
		So(pool.Len(), ShouldEqual, closed+1)

		client, err := pool.Get(nodes[0].ID)
		So(err, ShouldBeNil)
		defer func() { _ = client.Close() }()
		So(client.(*pooledClient).Client, ShouldPointTo, clients[closed].Client)
		So(client.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}), ShouldBeNil)
		So(pool.Len(), ShouldEqual, 0)
		for _, client := range clients[:closed] {
			So(client.Client.Close(), ShouldEqual, rpc.ErrShutdown) // the pool has closed it
		}
	})
}

func testCaller(c C, wg *sync.WaitGroup, pool NOClientPool, remote proto.NodeID, con int, quest int) {
	defer wg.Done()
	var finished int32
	caller := NewCallerWithPool(pool)
	iwg := &sync.WaitGroup{}
	defer iwg.Wait()
	for i := 0; i < con; i++ {
		iwg.Add(1)
		go func(c C) {
			defer iwg.Done()
			for atomic.AddInt32(&finished, 1) < int32(quest) {
				err := caller.CallNode(remote, "Count.Add", &AddReq{Delta: 1}, &AddResp{})
				c.So(err, ShouldBeNil)
			}
		}(c)
	}
}

func testPCaller(c C, wg *sync.WaitGroup, pool NOClientPool, remote proto.NodeID, con int, quest int) {
	defer wg.Done()
	var finished int32
	caller := NewPersistentCallerWithPool(pool, remote)
	defer caller.Close()
	iwg := &sync.WaitGroup{}
	defer iwg.Wait()
	for i := 0; i < con; i++ {
		iwg.Add(1)
		go func(c C) {
			defer iwg.Done()
			for atomic.AddInt32(&finished, 1) < int32(quest) {
				err := caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{})
				c.So(err, ShouldBeNil)
			}
		}(c)
	}
}

func BenchmarkRPCComponents(b *testing.B) {
	originLevel := log.GetLevel()
	defer log.SetLevel(originLevel)
	log.SetLevel(log.FatalLevel)
	nodes, stop, err := setupEnvironment(1, AcceptNAConn)
	if err != nil {
		b.Fatal("failed to setup servers")
	}
	defer stop()

	b.Run("CallerWithPool", func(b *testing.B) {
		pool := &ClientPool{}
		defer func() { _ = pool.Close() }()
		benchCaller(b, NewCallerWithPool(pool), nodes[0].ID)
	})
	b.Run("CallerWithoutPool", func(b *testing.B) {
		benchCaller(b, NewCallerWithPool(&nilPool{}), nodes[0].ID)
	})
	b.Run("PCaller", func(b *testing.B) {
		pool := &ClientPool{}
		defer func() { _ = pool.Close() }()
		benchPCaller(b, NewPersistentCallerWithPool(pool, nodes[0].ID))
	})
}

func TestRPCComponents(t *testing.T) {
	Convey("Setup a single server for pool test", t, func(c C) {
		nodes, stop, err := setupEnvironment(1, AcceptNAConn)
		So(err, ShouldBeNil)
		defer stop()

		target := nodes[0].ID
		pool := &ClientPool{}
		defer func() { _ = pool.Close() }()

		So(pool.Len(), ShouldEqual, 0)
		cli1, err := pool.GetEx(target, true)
		So(err, ShouldBeNil)
		_ = cli1.Close()
		So(pool.Len(), ShouldEqual, 0)

		cli2, err := pool.GetEx(target, false)
		So(err, ShouldBeNil)
		_ = cli2.Close()
		So(pool.Len(), ShouldEqual, 1)

		So(pool.Len(), ShouldEqual, 1)
		pool.Remove(target)
		So(pool.Len(), ShouldEqual, 0)

		Convey("Test pool functionality", func() {
			var resp AddResp
			// Test broken pipe
			cli3, err := pool.GetEx(target, false)
			So(err, ShouldBeNil)
			err = cli3.Call("Count.Add", &AddReq{Delta: 1}, &resp)
			So(err, ShouldBeNil)
			_ = cli3.(*pooledClient).Client.Close() // close underlying client, should produce an error upon any following Call
			err = cli3.Call("Count.Add", &AddReq{Delta: 1}, &resp)
			So(err, ShouldNotBeNil)
			_ = cli3.Close() // should not return a broken client to pool
			So(pool.Len(), ShouldEqual, 0)
		})

		Convey("Test caller functionality", func() {
			pool := &ClientPool{}
			defer func() { _ = pool.Close() }()
			caller := NewPersistentCallerWithPool(pool, target)
			defer caller.Close()

			// Set a bad client with raw tcp
			rawconn, err := net.Dial("tcp", nodes[0].Addr)
			So(err, ShouldBeNil)
			caller.client = NewClient(rawconn)
			err = caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}) // should return err and drop the client
			So(err, ShouldNotBeNil)
			err = caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}) // should be no err
			So(err, ShouldBeNil)

			// A call that fails late does not close the connection that the pool gave out again
			old := caller.client
			So(caller.dropClient(old), ShouldBeTrue)
			So(pool.Len(), ShouldEqual, 1)
			err = caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{}) // takes the connection from the pool
			So(err, ShouldBeNil)
			So(pool.Len(), ShouldEqual, 0)
			client := caller.client
			So(caller.dropClient(old), ShouldBeFalse)
			err = caller.Call("Count.Add", &AddReq{Delta: 1}, &AddResp{})
			So(err, ShouldBeNil)
			So(caller.client, ShouldPointTo, client)
		})
	})

	Convey("Setup servers", t, func(c C) {
		nodes, stop, err := setupEnvironment(10, AcceptNAConn)
		So(err, ShouldBeNil)
		defer stop()

		var (
			totalQuest    = 1000 // of each server
			callerCount   = 10   // of each server
			callerConcurr = 10   // of each caller
		)

		Convey("Test RCP call with Caller", func(c C) {
			pool := &ClientPool{}
			defer func() {
				_ = pool.Close()
				So(pool.Len(), ShouldEqual, 0)
			}()

			wg := &sync.WaitGroup{}
			for _, v := range nodes {
				for i := 0; i < callerCount; i++ {
					wg.Add(1)
					go testCaller(
						c, wg, pool, v.ID, callerConcurr, totalQuest/(callerCount*callerConcurr))
				}
			}
			wg.Wait()
			So(pool.Len(), ShouldBeGreaterThan, 0)
		})

		Convey("Test RCP call with PCaller", func(c C) {
			pool := &ClientPool{}
			defer func() {
				_ = pool.Close()
				So(pool.Len(), ShouldEqual, 0)
			}()

			wg := &sync.WaitGroup{}
			for _, v := range nodes {
				for i := 0; i < callerCount; i++ {
					wg.Add(1)
					go testPCaller(
						c, wg, pool, v.ID, callerConcurr, totalQuest/(callerCount*callerConcurr))
				}
			}
			wg.Wait()
			So(pool.Len(), ShouldBeGreaterThan, 0)
		})
	})
}

func TestRecordRPCCost(t *testing.T) {
	Convey("Bug: bad critical section for multiple values", t, func(c C) {
		var (
			start      = time.Now()
			rounds     = 1000
			concurrent = 10
			wg         = &sync.WaitGroup{}
			body       = func(i int) {
				defer func() {
					c.So(recover(), ShouldBeNil)
					wg.Done()
				}()
				recordRPCCost(start, fmt.Sprintf("M%d", i), nil)
			}
		)
		for i := 0; i < rounds; i++ {
			for j := 0; j < concurrent; j++ {
				wg.Add(1)
				go body(i)
			}
			wg.Wait()
		}
	})
}
