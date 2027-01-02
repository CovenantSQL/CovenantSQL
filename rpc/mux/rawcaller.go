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

package mux

import (
	"fmt"
	"net"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/rpc"
)

// RawCaller defines a raw rpc caller without any encryption.
type RawCaller struct {
	*rpc.PersistentCaller
}

// NewRawCaller creates the raw rpc caller to target node.
func NewRawCaller(targetAddr string) *RawCaller {
	return &RawCaller{
		PersistentCaller: rpc.NewPersistentCallerWithPool(rawDialer{}, proto.NodeID(targetAddr)),
	}
}

// New returns brand new caller.
func (c *RawCaller) New() rpc.PCaller {
	return NewRawCaller(c.Target())
}

// rawDialer implements rpc.NOClientPool with a new connection for each client. The node ID is the
// address of the target.
type rawDialer struct{}

// Get dials the target.
func (rawDialer) Get(target proto.NodeID) (rpc.Client, error) {
	conn, err := net.DialTimeout("tcp", string(target), conf.TCPDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("dial to target %s failed: %w", target, err)
	}
	stream, err := NewOneOffMuxConn(conn)
	if err != nil {
		return nil, err
	}
	return rpc.NewClient(stream), nil
}

// GetEx dials the target.
func (d rawDialer) GetEx(target proto.NodeID, _ bool) (rpc.Client, error) {
	return d.Get(target)
}

// Close does nothing, because the clients own their connections.
func (rawDialer) Close() error {
	return nil
}
