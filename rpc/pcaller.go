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

package rpc

import (
	"fmt"
	"net/rpc"
	"sync"
	"time"

	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
)

// PersistentCaller is a wrapper for session pooling and RPC calling.
type PersistentCaller struct {
	pool   NOClientPool
	client Client
	//TargetAddr string
	TargetID proto.NodeID
	sync.Mutex
}

// NewPersistentCallerWithPool returns a persistent RPCCaller.
//
//	IMPORTANT: If a PersistentCaller is firstly used by a DHT.Ping, which is an anonymous
//	ETLS connection. It should not be used by any other RPC except DHT.Ping.
func NewPersistentCallerWithPool(pool NOClientPool, target proto.NodeID) *PersistentCaller {
	return &PersistentCaller{
		pool:     pool,
		TargetID: target,
	}
}

func (c *PersistentCaller) getClient(isAnonymous bool) (client Client, err error) {
	c.Lock()
	defer c.Unlock()
	if c.client == nil {
		c.client, err = DialToNodeWithPool(c.pool, c.TargetID, isAnonymous)
		if err != nil {
			err = fmt.Errorf("dial to node failed: %w", err)
			return
		}
		//c.TargetAddr = conn.RemoteAddr().String()
	}
	return c.client, nil
}

// dropClient closes client if the next call would use it, and reports whether that was the case.
// Otherwise it has been closed already, and may belong to another caller of the pool.
func (c *PersistentCaller) dropClient(client Client) (dropped bool) {
	c.Lock()
	defer c.Unlock()
	if dropped = c.client == client; dropped {
		_ = client.Close()
		c.client = nil
	}
	return
}

// Call invokes the named function, waits for it to complete, and returns its error status.
func (c *PersistentCaller) Call(method string, args interface{}, reply interface{}) (err error) {
	startTime := time.Now()
	defer func() {
		recordRPCCost(startTime, method, err)
	}()

	isAnonymous := (method == route.DHTPing.String())
	client, err := c.getClient(isAnonymous)
	if err != nil {
		err = fmt.Errorf("init PersistentCaller client failed: %w", err)
		return
	}
	err = client.Call(method, args, reply)
	if err == rpc.ErrShutdown && c.dropClient(client) {
		// The connection broke before this call, and net/rpc did not send the request. If another
		// call or Close had closed the client, the request might have been sent.
		if client, err = c.getClient(isAnonymous); err != nil {
			err = fmt.Errorf("reconnect failed: %w", err)
			return
		}
		err = client.Call(method, args, reply)
	}
	if err != nil {
		if _, ok := err.(rpc.ServerError); !ok {
			// The client may not be usable any more, so the next call gets another one. The node may
			// have executed this request: do not send it again.
			c.dropClient(client)
		}
		err = fmt.Errorf("call %s failed: %w", method, err)
	}
	return
}

// ResetClient resets client.
func (c *PersistentCaller) ResetClient() (err error) {
	c.Lock()
	if c.client != nil {
		_ = c.client.Close()
	}
	c.client = nil
	c.Unlock()
	return
}

// Close closes the stream and RPC client.
func (c *PersistentCaller) Close() {
	_ = c.ResetClient()
}

// Target returns the request target for logging purpose.
func (c *PersistentCaller) Target() string {
	return string(c.TargetID)
}

// New returns brand new persistent caller.
func (c *PersistentCaller) New() PCaller {
	return NewPersistentCaller(c.TargetID)
}
