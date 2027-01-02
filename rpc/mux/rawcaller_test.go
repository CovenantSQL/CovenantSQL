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
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/rpc"
)

type testService struct{}

func (s *testService) Test(req *int, resp *int) (err error) {
	*resp = *req + 1
	return
}

func (s *testService) TestFailed(req *int, resp *interface{}) (err error) {
	return errors.New("failed")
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
		client := c.client
		err = c.Call("Test.TestFailed", 1, nil)
		So(err, ShouldNotBeNil)
		So(errors.Unwrap(err).Error(), ShouldEqual, "failed")
		So(c.client, ShouldPointTo, client) // the error does not concern the connection

		// a connection that the node resets is dropped
		rl, err := net.Listen("tcp", "127.0.0.1:0")
		So(err, ShouldBeNil)
		defer rl.Close()
		go func() {
			conn, err := rl.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Read(make([]byte, 1))
			_ = conn.(*net.TCPConn).SetLinger(0) // close with a reset
			_ = conn.Close()
		}()
		conn, err := net.Dial("tcp", rl.Addr().String())
		So(err, ShouldBeNil)
		c.Close()
		c.client = rpc.NewClient(conn)
		err = c.Call("Test.Test", 1, &resp)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "connection reset by peer")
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
