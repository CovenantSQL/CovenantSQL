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
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/rpc"
)

type testService struct {
	slow  int32         // number of TestSlow calls
	began chan struct{} // receives a value when TestSlow begins
}

func (s *testService) Test(req *int, resp *int) (err error) {
	*resp = *req + 1
	return
}

func (s *testService) TestFailed(req *int, resp *interface{}) (err error) {
	return errors.New("failed")
}

func (s *testService) TestShutDown(req *int, resp *interface{}) (err error) {
	return errors.New("shut down")
}

func (s *testService) TestSlow(req *int, resp *int) (err error) {
	atomic.AddInt32(&s.slow, 1)
	s.began <- struct{}{}
	time.Sleep(time.Second)
	return
}

// resetListener keeps the last connection that it accepted.
type resetListener struct {
	net.Listener
	accepted int32
	last     atomic.Value
}

func (l *resetListener) Accept() (conn net.Conn, err error) {
	if conn, err = l.Listener.Accept(); err == nil {
		l.last.Store(conn)
		atomic.AddInt32(&l.accepted, 1)
	}
	return
}

// reset closes the last connection with a TCP reset.
func (l *resetListener) reset() {
	conn := l.last.Load().(*net.TCPConn)
	_ = conn.SetLinger(0)
	_ = conn.Close()
}

func TestRawCaller(t *testing.T) {
	Convey("test raw caller methods", t, func() {
		s := NewServer().WithAcceptConnFunc(rpc.AcceptRawConn)
		err := s.RegisterService("Test", &testService{})
		So(err, ShouldBeNil)
		l, err := net.Listen("tcp", ":0")
		So(err, ShouldBeNil)
		s.SetListener(l)
		go s.Serve()
		defer s.Stop()
		c := NewRawCaller(l.Addr().String())
		defer c.Close()
		var resp int
		err = c.Call("Test.Test", 1, &resp)
		So(err, ShouldBeNil)
		So(resp, ShouldEqual, 2)
		err = c.Call("Test.TestFailed", 1, nil)
		So(err, ShouldNotBeNil)
		So(errors.Unwrap(err).Error(), ShouldEqual, "failed")
		err = c.Call("Test.TestShutDown", 1, nil)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "shut down")
		So(c.Target(), ShouldEqual, l.Addr().String())
		err = c.Call("Test.Test", 2, &resp)
		So(err, ShouldBeNil)
		So(resp, ShouldEqual, 3)

		// test new client
		c2 := c.New()
		defer c2.Close()
		err = c2.Call("Test.Test", 4, &resp)
		So(err, ShouldBeNil)
		So(resp, ShouldEqual, 5)
	})
}

func TestRawCallerReset(t *testing.T) {
	Convey("test a raw caller whose connection is reset", t, func() {
		service := &testService{began: make(chan struct{}, 2)}
		s := NewServer().WithAcceptConnFunc(rpc.AcceptRawConn)
		err := s.RegisterService("Test", service)
		So(err, ShouldBeNil)
		tl, err := net.Listen("tcp", "127.0.0.1:0")
		So(err, ShouldBeNil)
		l := &resetListener{Listener: tl}
		s.SetListener(l)
		go s.Serve()
		defer s.Stop()
		c := NewRawCaller(l.Addr().String())
		defer c.Close()
		var resp int
		So(c.Call("Test.Test", 1, &resp), ShouldBeNil)

		// an error of the server does not concern the connection, whatever its text is
		So(c.Call("Test.TestShutDown", 1, nil), ShouldNotBeNil)
		So(c.Call("Test.Test", 1, &resp), ShouldBeNil)
		So(atomic.LoadInt32(&l.accepted), ShouldEqual, 1)

		// a reset between two calls
		l.reset()
		time.Sleep(200 * time.Millisecond)
		So(c.Call("Test.Test", 2, &resp), ShouldBeNil)
		So(resp, ShouldEqual, 3)
		So(atomic.LoadInt32(&l.accepted), ShouldEqual, 2)

		// a reset during a call, whose request is not sent again
		go func() {
			<-service.began
			l.reset()
		}()
		err = c.Call("Test.TestSlow", 1, &resp)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "connection reset by peer")
		So(c.Call("Test.Test", 3, &resp), ShouldBeNil)
		So(resp, ShouldEqual, 4)
		So(atomic.LoadInt32(&service.slow), ShouldEqual, 1)

		// the same if the caller is closed during a call
		go func() {
			<-service.began
			c.Close()
		}()
		So(c.Call("Test.TestSlow", 1, &resp), ShouldNotBeNil)
		So(c.Call("Test.Test", 4, &resp), ShouldBeNil)
		So(resp, ShouldEqual, 5)
		So(atomic.LoadInt32(&service.slow), ShouldEqual, 2)

		// a request that cannot be encoded may leave a part of it in the connection
		So(c.Call("Test.Test", complex(1, 2), &resp), ShouldNotBeNil)
		So(c.Call("Test.Test", 5, &resp), ShouldBeNil)
		So(resp, ShouldEqual, 6)
	})
}
