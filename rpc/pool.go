/*
 * Copyright 2018-2019 The CovenantSQL Authors.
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
	"errors"
	"fmt"
	"net"
	"net/rpc"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/proto"
)

// physicalClient is a client that knows whether its connection is broken.
type physicalClient struct {
	*rpc.Client
	conn *pooledConn
}

// pooledConn records that reading failed. The rpc.Client, which always reads, sends nothing after
// that, but it only tells so to the next call.
type pooledConn struct {
	net.Conn
	broken atomic.Bool
}

func (c *pooledConn) Read(b []byte) (n int, err error) {
	if n, err = c.Conn.Read(b); err != nil {
		c.broken.Store(true)
	}
	return
}

type pooledClient struct {
	*physicalClient

	// Fields for pooling
	sync.Mutex
	freelist *freelist
	lastErr  error
}

func (c *pooledClient) SetLastErr(err error) {
	c.Lock()
	defer c.Unlock()
	if err != nil {
		c.lastErr = err
	}
}

// Call overwrites the Close method of client.
func (c *pooledClient) Call(serviceMethod string, args interface{}, reply interface{}) error {
	err := c.Client.Call(serviceMethod, args, reply)
	if err != nil { // TODO(leventeliu): check recoverable errors
		c.SetLastErr(err)
	}
	return err
}

// TODO(leventeliu): call with Client.Go still needs to explicitly set last error.

// Close overwrites the Close method of client.
func (c *pooledClient) Close() error {
	c.Lock()
	if c.freelist != nil && c.lastErr == nil {
		err := c.freelist.put(c.physicalClient) // unwrap
		c.freelist = nil
		c.Unlock()
		return err
	}
	c.Unlock()
	return c.Client.Close()
}

type freelist struct {
	sync.RWMutex
	target proto.NodeID
	freeCh chan *physicalClient
}

func (l *freelist) close() error {
	l.Lock()
	defer l.Unlock()
	close(l.freeCh)
	var errmsgs []string
	for s := range l.freeCh {
		if err := s.Close(); err != nil {
			errmsgs = append(errmsgs, err.Error())
		}
	}
	l.freeCh = nil // set to nil explicitly to force close in freelist.put
	if len(errmsgs) > 0 {
		return fmt.Errorf("close free list %s: %w", l.target, errors.New(strings.Join(errmsgs, ", ")))
	}
	return nil
}

func (l *freelist) put(cli *physicalClient) (err error) {
	l.RLock() // note that this is read op on the freelist aspect
	defer l.RUnlock()
	select {
	case l.freeCh <- cli:
	default:
		err = cli.Close()
	}
	return
}

// getFree returns an idle client, and closes those whose connection broke while they were idle.
func (l *freelist) getFree() (cli *physicalClient, ok bool) {
	l.RLock()
	defer l.RUnlock()
	for {
		select {
		case cli = <-l.freeCh:
			if !cli.conn.broken.Load() {
				return cli, true
			}
			_ = cli.Close()
		default:
			return nil, false
		}
	}
}

func (l *freelist) get() (cli Client, err error) {
	var (
		raw *physicalClient
		ok  bool
	)
	if raw, ok = l.getFree(); !ok {
		if raw, err = l.newClient(); err != nil {
			return
		}
	}
	return &pooledClient{
		physicalClient: raw, // wrap
		freelist:       l,
	}, nil
}

// len returns physical connection count.
func (l *freelist) len() int {
	l.RLock()
	defer l.RUnlock()
	return len(l.freeCh)
}

func (l *freelist) newClient() (*physicalClient, error) {
	conn, err := DialDirect(l.target, false)
	if err != nil {
		return nil, fmt.Errorf("dialing new connection failed: %w", err)
	}
	pooled := &pooledConn{Conn: conn}
	return &physicalClient{Client: NewClient(pooled), conn: pooled}, nil
}

// ClientPool is the struct type of connection pool.
type ClientPool struct {
	nodeFreeLists sync.Map // proto.NodeID -> freelist
}

func (p *ClientPool) loadFreeList(id proto.NodeID) (list *freelist, ok bool) {
	var v interface{}
	if v, ok = p.nodeFreeLists.Load(id); ok {
		list = v.(*freelist)
		return
	}
	v, ok = p.nodeFreeLists.LoadOrStore(id, &freelist{
		target: id,
		freeCh: make(chan *physicalClient, conf.MaxRPCPoolPhysicalConnection),
	})
	list = v.(*freelist)
	return
}

// Get returns existing freelist to the node, if not exist try best to create one.
func (p *ClientPool) Get(id proto.NodeID) (cli Client, err error) {
	list, _ := p.loadFreeList(id)
	return list.get()
}

// GetEx returns a client with an one-off connection if it's anonymous,
// otherwise returns existing freelist with Get.
func (p *ClientPool) GetEx(id proto.NodeID, isAnonymous bool) (cli Client, err error) {
	if isAnonymous {
		conn, err := DialDirect(id, true)
		if err != nil {
			return nil, err
		}
		return NewClient(conn), nil
	}
	return p.Get(id)
}

// Remove the node freelist in the pool.
func (p *ClientPool) Remove(id proto.NodeID) {
	v, ok := p.nodeFreeLists.Load(id)
	if ok {
		_ = v.(*freelist).close()
		p.nodeFreeLists.Delete(id)
	}
	return
}

// Close closes all FreeLists in the pool.
func (p *ClientPool) Close() error {
	var errmsgs []string
	p.nodeFreeLists.Range(func(k, v interface{}) bool {
		if err := v.(*freelist).close(); err != nil {
			errmsgs = append(errmsgs, err.Error())
		}
		return true
	})
	if len(errmsgs) > 0 {
		return fmt.Errorf("close connection pool: %w", errors.New(strings.Join(errmsgs, ", ")))
	}
	return nil
}

// Len returns the connection count in the pool.
func (p *ClientPool) Len() (total int) {
	p.nodeFreeLists.Range(func(k, v interface{}) bool {
		total += v.(*freelist).len()
		return true
	})
	return
}

var (
	defaultPool = &ClientPool{}
)
