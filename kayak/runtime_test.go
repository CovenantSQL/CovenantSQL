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

package kayak_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mock_conn "github.com/jordwest/mock-conn"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/xtaci/smux"

	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/etls"
	"github.com/CovenantSQL/CovenantSQL/kayak"
	kt "github.com/CovenantSQL/CovenantSQL/kayak/types"
	kl "github.com/CovenantSQL/CovenantSQL/kayak/wal"
	"github.com/CovenantSQL/CovenantSQL/proto"
	crpc "github.com/CovenantSQL/CovenantSQL/rpc"
	"github.com/CovenantSQL/CovenantSQL/storage"
	"github.com/CovenantSQL/CovenantSQL/utils"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

var letterRunes = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")

func RandStringRunes(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letterRunes[rand.Intn(len(letterRunes))]
	}
	return string(b)
}

type sqliteStorage struct {
	st  *storage.Storage
	dsn string
	seq uint64
	// broken makes Commit fail
	broken bool
}

var errBroken = errors.New("storage is broken")

type queryStructure struct {
	ConnID    uint64
	SeqNo     uint64
	Timestamp int64
	Queries   []storage.Query
}

func newSQLiteStorage(dsn string) (s *sqliteStorage, err error) {
	s = &sqliteStorage{}
	s.st, err = storage.New(dsn)
	s.dsn = dsn
	return
}

func (s *sqliteStorage) EncodePayload(request interface{}) (data []byte, err error) {
	var buf *bytes.Buffer
	if buf, err = utils.EncodeMsgPack(request); err != nil {
		err = fmt.Errorf("encode payload failed: %w", err)
		return
	}

	data = buf.Bytes()
	return
}

func (s *sqliteStorage) DecodePayload(data []byte) (request interface{}, err error) {
	var req *queryStructure
	if err = utils.DecodeMsgPack(data, &req); err != nil {
		err = fmt.Errorf("decode payload failed: %w", err)
		return
	}

	request = req
	return
}

func (s *sqliteStorage) Check(data interface{}) (err error) {
	// no check
	return nil
}

func (s *sqliteStorage) Seq() uint64 {
	return atomic.LoadUint64(&s.seq)
}

func (s *sqliteStorage) Commit(data interface{}, offset uint64, isLeader bool) (result interface{}, err error) {
	if s.broken {
		return nil, errBroken
	}
	if offset != s.Seq() {
		err = errors.New("invalid offset")
		return
	}
	var d *queryStructure
	var ok bool
	if d, ok = data.(*queryStructure); !ok {
		err = errors.New("invalid data")
		return
	}

	if result, err = s.st.Exec(context.Background(), d.Queries); err == nil {
		atomic.AddUint64(&s.seq, 1)
	}

	return
}

func (s *sqliteStorage) Query(ctx context.Context, queries []storage.Query) (columns []string, types []string,
	data [][]interface{}, err error) {
	return s.st.Query(ctx, queries)
}

func (s *sqliteStorage) Close() {
	if s.st != nil {
		s.st.Close()
	}
}

// recorder records the requests that it executes. It fails those that start with "bad".
type recorder struct {
	checked  func()
	decoded  func()
	seq      uint64
	requests []string
}

func (r *recorder) EncodePayload(req interface{}) ([]byte, error) {
	return []byte(req.(string)), nil
}

func (r *recorder) DecodePayload(data []byte) (interface{}, error) {
	if r.decoded != nil {
		r.decoded()
	}
	return string(data), nil
}

func (r *recorder) Check(interface{}) error {
	if r.checked != nil {
		r.checked()
	}
	return nil
}

func (r *recorder) Seq() uint64 {
	return r.seq
}

func (r *recorder) Commit(req interface{}, offset uint64, isLeader bool) (result interface{}, err error) {
	r.requests = append(r.requests, fmt.Sprint(req, " at ", offset, ", leader ", isLeader))
	if strings.HasPrefix(req.(string), "bad") {
		return nil, errors.New("bad request")
	}
	r.seq++
	return
}

// hookedWal does not write logs while err is set, and calls written after each log.
type hookedWal struct {
	kt.Wal
	err     error
	written func()
}

func (w *hookedWal) Write(l *kt.Log) error {
	if w.err != nil {
		return w.err
	}
	err := w.Wal.Write(l)
	if w.written != nil {
		w.written()
	}
	return err
}

// failingCaller counts the calls that it fails.
type failingCaller struct {
	calls atomic.Int32
}

func (c *failingCaller) Call(string, interface{}, interface{}) error {
	c.calls.Add(1)
	return errors.New("no answer")
}

type fakeMux struct {
	mux map[proto.NodeID]*fakeService
}

func newFakeMux() *fakeMux {
	return &fakeMux{
		mux: make(map[proto.NodeID]*fakeService),
	}
}

func (m *fakeMux) register(nodeID proto.NodeID, s *fakeService) {
	m.mux[nodeID] = s
}

func (m *fakeMux) get(nodeID proto.NodeID) *fakeService {
	return m.mux[nodeID]
}

type fakeService struct {
	rt *kayak.Runtime
	s  *rpc.Server
}

func newFakeService(rt *kayak.Runtime) (fs *fakeService) {
	fs = &fakeService{
		rt: rt,
		s:  rpc.NewServer(),
	}

	fs.s.RegisterName("Test", fs)

	return
}

func (s *fakeService) Apply(req *kt.ApplyRequest, resp *interface{}) (err error) {
	// add some delay for timeout test
	return s.rt.FollowerApply(req.GetNodeID().ToNodeID(), req.Log)
}

func (s *fakeService) Fetch(req *kt.FetchRequest, resp *kt.FetchResponse) (err error) {
	var l *kt.Log
	if l, err = s.rt.Fetch(req.GetContext(), req.GetNodeID().ToNodeID(), req.Index); err != nil {
		return
	}

	resp.Log = l
	return
}

func (s *fakeService) serveConn(c net.Conn, remote proto.NodeID) {
	s.s.ServeCodec(crpc.NewNodeAwareServerCodec(context.Background(), utils.GetMsgPackServerCodec(c), remote.ToRawNodeID()))
}

type fakeCaller struct {
	m      *fakeMux
	target proto.NodeID
	s      *smux.Session
}

// newFakeCaller returns a caller from node self to node nodeID.
func newFakeCaller(m *fakeMux, self, nodeID proto.NodeID) (c *fakeCaller) {
	fakeConn := mock_conn.NewConn()
	cipher1 := etls.NewCipher([]byte("123"))
	cipher2 := etls.NewCipher([]byte("123"))
	serverConn := etls.NewConn(fakeConn.Server, cipher1)
	clientConn := etls.NewConn(fakeConn.Client, cipher2)

	muxSess, _ := smux.Server(serverConn, smux.DefaultConfig())
	go func() {
		for {
			s, err := muxSess.AcceptStream()
			if err != nil {
				break
			}

			go c.m.get(c.target).serveConn(s, self)
		}
	}()

	muxClientSess, _ := smux.Client(clientConn, smux.DefaultConfig())

	c = &fakeCaller{
		m:      m,
		target: nodeID,
		s:      muxClientSess,
	}

	return
}

func (c *fakeCaller) Call(method string, req interface{}, resp interface{}) (err error) {
	s, err := c.s.OpenStream()
	client := rpc.NewClientWithCodec(utils.GetMsgPackClientCodec(s))
	defer client.Close()

	return client.Call(method, req, resp)
}

func TestRuntime(t *testing.T) {
	Convey("runtime test", t, func(c C) {
		lvl := log.GetLevel()
		log.SetLevel(log.DebugLevel)
		defer log.SetLevel(lvl)

		db1, err := newSQLiteStorage("test1.db")
		So(err, ShouldBeNil)
		defer func() {
			db1.Close()
			os.Remove("test1.db")
		}()
		db2, err := newSQLiteStorage("test2.db")
		So(err, ShouldBeNil)
		defer func() {
			db2.Close()
			os.Remove("test2.db")
		}()

		node1 := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		node2 := proto.NodeID("000005f4f22c06f76c43c4f48d5a7ec1309cc94030cbf9ebae814172884ac8b5")

		peers := &proto.Peers{
			PeersHeader: proto.PeersHeader{
				Leader: node1,
				Servers: []proto.NodeID{
					node1,
					node2,
				},
			},
		}

		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		err = peers.Sign(privKey)
		So(err, ShouldBeNil)

		wal1 := kl.NewMemWal()
		defer wal1.Close()
		cfg1 := &kt.RuntimeConfig{
			Handler:          db1,
			PrepareThreshold: 1.0,
			CommitThreshold:  1.0,
			PrepareTimeout:   time.Second,
			CommitTimeout:    10 * time.Second,
			LogWaitTimeout:   10 * time.Second,
			Peers:            peers,
			Wal:              wal1,
			NodeID:           node1,
			ServiceName:      "Test",
			ApplyMethodName:  "Apply",
		}
		rt1, err := kayak.NewRuntime(cfg1)
		So(err, ShouldBeNil)

		wal2 := kl.NewMemWal()
		defer wal2.Close()
		cfg2 := &kt.RuntimeConfig{
			Handler:          db2,
			PrepareThreshold: 1.0,
			CommitThreshold:  1.0,
			PrepareTimeout:   time.Second,
			CommitTimeout:    10 * time.Second,
			LogWaitTimeout:   10 * time.Second,
			Peers:            peers,
			Wal:              wal2,
			NodeID:           node2,
			ServiceName:      "Test",
			ApplyMethodName:  "Apply",
		}
		rt2, err := kayak.NewRuntime(cfg2)
		So(err, ShouldBeNil)

		m := newFakeMux()
		fs1 := newFakeService(rt1)
		m.register(node1, fs1)
		fs2 := newFakeService(rt2)
		m.register(node2, fs2)

		fakeCaller2Node1 := newFakeCaller(m, node2, node1)
		fakeCaller2Node2 := newFakeCaller(m, node1, node2)
		rt1.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node2
		}
		rt1.TrackerNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node2
		}
		rt2.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node1
		}
		rt2.TrackerNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node1
		}

		err = rt1.Start()
		So(err, ShouldBeNil)
		defer rt1.Shutdown()

		err = rt2.Start()
		So(err, ShouldBeNil)
		defer rt2.Shutdown()

		q1 := &queryStructure{
			Queries: []storage.Query{
				{Pattern: "CREATE TABLE IF NOT EXISTS test (t1 text, t2 text, t3 text)"},
			},
		}
		So(err, ShouldBeNil)

		r1 := RandStringRunes(333)
		r2 := RandStringRunes(333)
		r3 := RandStringRunes(333)

		q2 := &queryStructure{
			Queries: []storage.Query{
				{
					Pattern: "INSERT INTO test (t1, t2, t3) VALUES(?, ?, ?)",
					Args: []sql.NamedArg{
						sql.Named("", r1),
						sql.Named("", r2),
						sql.Named("", r3),
					},
				},
			},
		}

		rt1.Apply(context.Background(), q1)
		rt2.Apply(context.Background(), q2)
		rt1.Apply(context.Background(), q2)
		db1.Query(context.Background(), []storage.Query{
			{Pattern: "SELECT * FROM test"},
		})

		var count uint64
		atomic.StoreUint64(&count, 1)

		for i := 0; i != 2000; i++ {
			atomic.AddUint64(&count, 1)
			q := &queryStructure{
				Queries: []storage.Query{
					{
						Pattern: "INSERT INTO test (t1, t2, t3) VALUES(?, ?, ?)",
						Args: []sql.NamedArg{
							sql.Named("", r1),
							sql.Named("", r2),
							sql.Named("", r3),
						},
					},
				},
			}

			_, _, err = rt1.Apply(context.Background(), q)
			So(err, ShouldBeNil)
		}

		// only peers may fetch logs from the leader
		l, err := rt1.Fetch(context.Background(), node2, 0)
		So(err, ShouldBeNil)
		So(l, ShouldNotBeNil)
		stranger := proto.NodeID("000003f49592f83d0473bddb70d543f1096b4ffed5e5f942a3117e256b7052b8")
		_, err = rt1.Fetch(context.Background(), stranger, 0)
		So(err, ShouldEqual, kt.ErrNotInPeer)

		// only the leader may send logs to a follower
		injected := *l
		injected.Index = 1 << 20
		So(rt2.FollowerApply(stranger, &injected), ShouldEqual, kt.ErrNotFromLeader)
		So(rt2.FollowerApply(node2, &injected), ShouldEqual, kt.ErrNotFromLeader)

		// test rollback: the follower must not execute a request that fails on the leader, even if only
		// the leader has a problem, because the next one gets its offset
		insert := func(t1 string) *queryStructure {
			return &queryStructure{Queries: []storage.Query{{
				Pattern: "INSERT INTO test (t1) VALUES(?)", Args: []sql.NamedArg{sql.Named("", t1)},
			}}}
		}
		db1.broken = true
		_, _, err = rt1.Apply(context.Background(), insert("refused"))
		So(err, ShouldEqual, errBroken)
		db1.broken = false
		_, index, err := rt1.Apply(context.Background(), insert("accepted"))
		So(err, ShouldBeNil)
		atomic.AddUint64(&count, 1)
		for _, db := range []*sqliteStorage{db1, db2} {
			_, _, rows, err := db.Query(context.Background(), []storage.Query{
				{Pattern: "SELECT t1 FROM test WHERE t2 IS NULL"},
			})
			So(err, ShouldBeNil)
			So(fmt.Sprintf("%s", rows), ShouldEqual, "[[accepted]]")
		}
		l, err = wal1.Get(index - 2) // before the prepare and the commit log of the last request
		So(err, ShouldBeNil)
		So(l.Type, ShouldEqual, kt.LogRollback)

		// test timeout
		q := &queryStructure{
			Queries: []storage.Query{
				{
					Pattern: "INSERT INTO test (t1, t2, t3) VALUES(?, ?, ?)",
					Args: []sql.NamedArg{
						sql.Named("", r1),
						sql.Named("", r2),
						sql.Named("", r3),
					},
				},
			},
		}
		cancelCtx, cancelCtxFunc := context.WithCancel(context.Background())
		cancelCtxFunc()
		_, _, err = rt1.Apply(cancelCtx, q)
		So(err, ShouldNotBeNil)

		total := atomic.LoadUint64(&count)
		_, _, d1, _ := db1.Query(context.Background(), []storage.Query{
			{Pattern: "SELECT COUNT(1) FROM test"},
		})
		So(d1, ShouldHaveLength, 1)
		So(d1[0], ShouldHaveLength, 1)
		So(fmt.Sprint(d1[0][0]), ShouldEqual, fmt.Sprint(total))

		_, _, d2, _ := db2.Query(context.Background(), []storage.Query{
			{Pattern: "SELECT COUNT(1) FROM test"},
		})
		So(d2, ShouldHaveLength, 1)
		So(d2[0], ShouldHaveLength, 1)
		So(fmt.Sprint(d2[0][0]), ShouldResemble, fmt.Sprint(total))
	})
	Convey("trivial cases", t, func() {
		node1 := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		node2 := proto.NodeID("000005f4f22c06f76c43c4f48d5a7ec1309cc94030cbf9ebae814172884ac8b5")
		node3 := proto.NodeID("000003f49592f83d0473bddb70d543f1096b4ffed5e5f942a3117e256b7052b8")

		peers := &proto.Peers{
			PeersHeader: proto.PeersHeader{
				Leader: node1,
				Servers: []proto.NodeID{
					node1,
					node2,
				},
			},
		}

		_, err := kayak.NewRuntime(nil)
		So(err, ShouldNotBeNil)
		_, err = kayak.NewRuntime(&kt.RuntimeConfig{})
		So(err, ShouldNotBeNil)
		_, err = kayak.NewRuntime(&kt.RuntimeConfig{
			Peers: peers,
		})
		So(err, ShouldNotBeNil)

		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		err = peers.Sign(privKey)
		So(err, ShouldBeNil)

		_, err = kayak.NewRuntime(&kt.RuntimeConfig{
			Peers:  peers,
			NodeID: node3,
		})
		So(err, ShouldNotBeNil)
	})
	Convey("test log loading", t, func() {
		w, err := kl.NewLevelDBWal("testLoad.db")
		defer os.RemoveAll("testLoad.db")
		So(err, ShouldBeNil)
		err = w.Write(&kt.Log{
			LogHeader: kt.LogHeader{
				Index:    0,
				Type:     kt.LogPrepare,
				Producer: proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			},
			Data: []byte("happy1"),
		})
		So(err, ShouldBeNil)
		err = w.Write(&kt.Log{
			LogHeader: kt.LogHeader{
				Index:    1,
				Type:     kt.LogPrepare,
				Producer: proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			},
			Data: []byte("happy1"),
		})
		So(err, ShouldBeNil)
		data := make([]byte, 24)
		binary.BigEndian.PutUint64(data, 0) // prepare log index
		binary.BigEndian.PutUint64(data, 0) // last commit index
		err = w.Write(&kt.Log{
			LogHeader: kt.LogHeader{
				Index:    2,
				Type:     kt.LogCommit,
				Producer: proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			},
			Data: data,
		})
		So(err, ShouldBeNil)
		data = make([]byte, 8)
		binary.BigEndian.PutUint64(data, 1) // prepare log index
		err = w.Write(&kt.Log{
			LogHeader: kt.LogHeader{
				Index:    3,
				Type:     kt.LogRollback,
				Producer: proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000"),
			},
			Data: data,
		})
		So(err, ShouldBeNil)
		w.Close()

		w, err = kl.NewLevelDBWal("testLoad.db")
		So(err, ShouldBeNil)
		defer w.Close()

		node1 := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		peers := &proto.Peers{
			PeersHeader: proto.PeersHeader{
				Leader:  node1,
				Servers: []proto.NodeID{node1},
			},
		}

		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		err = peers.Sign(privKey)
		So(err, ShouldBeNil)

		cfg := &kt.RuntimeConfig{
			Handler:          &recorder{seq: 1},
			PrepareThreshold: 1.0,
			CommitThreshold:  1.0,
			PrepareTimeout:   time.Second,
			CommitTimeout:    10 * time.Second,
			LogWaitTimeout:   10 * time.Second,
			Peers:            peers,
			Wal:              w,
			NodeID:           node1,
			ServiceName:      "Test",
			ApplyMethodName:  "Apply",
		}
		rt, err := kayak.NewRuntime(cfg)
		So(err, ShouldBeNil)

		So(rt.Start(), ShouldBeNil)
		So(func() { rt.Start() }, ShouldNotPanic)

		So(rt.Shutdown(), ShouldBeNil)
		So(func() { rt.Shutdown() }, ShouldNotPanic)
	})
	Convey("test log loading checks each commit", t, func() {
		node1 := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		peers := &proto.Peers{
			PeersHeader: proto.PeersHeader{
				Leader:  node1,
				Servers: []proto.NodeID{node1},
			},
		}
		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		So(peers.Sign(privKey), ShouldBeNil)

		producer := proto.NodeID("0000000000000000000000000000000000000000000000000000000000000000")
		commitData := func(numbers ...uint64) (data []byte) {
			for _, n := range numbers {
				data = binary.BigEndian.AppendUint64(data, n)
			}
			return
		}
		type request struct {
			payload string
			// commit has the index of the prepare log, that of the last commit log, and the offset
			commit []uint64
		}
		// load replays a WAL with a prepare and a commit log for each request.
		load := func(handler kt.Handler, requests ...request) error {
			dir := filepath.Join(t.TempDir(), "wal.db")
			w, err := kl.NewLevelDBWal(dir)
			So(err, ShouldBeNil)
			for i, r := range requests {
				index := uint64(i) * 2
				So(w.Write(&kt.Log{
					LogHeader: kt.LogHeader{Index: index, Type: kt.LogPrepare, Producer: producer}, Data: []byte(r.payload),
				}), ShouldBeNil)
				So(w.Write(&kt.Log{
					LogHeader: kt.LogHeader{Index: index + 1, Type: kt.LogCommit, Producer: producer}, Data: commitData(r.commit...),
				}), ShouldBeNil)
			}
			w.Close()

			w, err = kl.NewLevelDBWal(dir)
			So(err, ShouldBeNil)
			defer w.Close()
			_, err = kayak.NewRuntime(&kt.RuntimeConfig{
				Handler:          handler,
				PrepareThreshold: 1.0,
				CommitThreshold:  1.0,
				PrepareTimeout:   time.Second,
				CommitTimeout:    10 * time.Second,
				LogWaitTimeout:   10 * time.Second,
				Peers:            peers,
				Wal:              w,
				NodeID:           node1,
				ServiceName:      "Test",
				ApplyMethodName:  "Apply",
			})
			return err
		}

		done := &recorder{seq: 2}
		So(load(done, request{"a", []uint64{0, 0, 0}}, request{"b", []uint64{2, 1, 1}}), ShouldBeNil)
		So(done.requests, ShouldBeEmpty)
		// The last commit is wrong, and the offset is missing
		So(load(done, request{"a", []uint64{0, 0, 0}}, request{"b", []uint64{2, 0, 1}}), ShouldWrap, kt.ErrInvalidLog)
		So(load(done, request{"a", []uint64{0, 0}}), ShouldWrap, kt.ErrInvalidLog)

		// The node lacks the last requests
		behind := &recorder{seq: 1}
		So(load(behind, request{"a", []uint64{0, 0, 0}}, request{"b", []uint64{2, 1, 1}},
			request{"c", []uint64{4, 3, 2}}), ShouldBeNil)
		So(behind.requests, ShouldResemble, []string{"b at 1, leader true", "c at 2, leader true"})

		// A request that has succeeded before fails now. A follower gets it from a block.
		fails := request{"bad a", []uint64{0, 0, 0}}
		So(load(&recorder{}, fails), ShouldNotBeNil)
		peers.Leader = producer
		peers.Servers = append(peers.Servers, producer)
		So(peers.Sign(privKey), ShouldBeNil)
		So(load(&recorder{}, fails, request{"b", []uint64{2, 1, 1}}), ShouldBeNil)
	})
	Convey("test commit logs that a follower cannot execute", t, func() {
		leader := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		node := proto.NodeID("000005f4f22c06f76c43c4f48d5a7ec1309cc94030cbf9ebae814172884ac8b5")
		peers := &proto.Peers{PeersHeader: proto.PeersHeader{Leader: leader, Servers: []proto.NodeID{leader, node}}}
		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		So(peers.Sign(privKey), ShouldBeNil)
		handler, wal := &recorder{}, &hookedWal{Wal: kl.NewMemWal()}
		rt, err := kayak.NewRuntime(&kt.RuntimeConfig{
			Handler: handler, Peers: peers, Wal: wal, NodeID: node, LogWaitTimeout: 10 * time.Millisecond,
		})
		So(err, ShouldBeNil)
		fetches := &failingCaller{}
		rt.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller { return fetches }
		So(rt.Start(), ShouldBeNil)
		defer func() { _ = rt.Shutdown() }()
		apply := func(index uint64, logType kt.LogType, data []byte) error {
			done := make(chan error, 1)
			go func() {
				done <- rt.FollowerApply(leader, &kt.Log{
					LogHeader: kt.LogHeader{Index: index, Type: logType, Producer: leader}, Data: data,
				})
			}()
			select {
			case err := <-done:
				return err
			case <-time.After(5 * time.Second):
				return errors.New("the log is neither applied nor refused")
			}
		}
		commitData := func(prepare, last, offset uint64) []byte {
			data := binary.BigEndian.AppendUint64(nil, prepare)
			return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(data, last), offset)
		}
		So(apply(0, kt.LogPrepare, []byte("a")), ShouldBeNil)
		So(apply(1, kt.LogPrepare, []byte("b")), ShouldBeNil)
		So(apply(2, kt.LogCommit, commitData(0, 0, 0)), ShouldBeNil)
		So(apply(3, kt.LogPrepare, []byte("c")), ShouldBeNil)

		wal.err = errors.New("no space")
		So(apply(4, kt.LogCommit, commitData(1, 2, 1)), ShouldWrap, wal.err)
		wal.err = nil
		// Log 3 is no commit log
		So(apply(4, kt.LogCommit, commitData(1, 3, 1)), ShouldWrap, kt.ErrInvalidLog)

		// The same log twice: none gets into the queue before both have come
		var both sync.WaitGroup
		both.Add(2)
		handler.decoded = func() {
			both.Done()
			both.Wait()
		}
		errs := make(chan error)
		for i := 0; i < 2; i++ {
			go func() { errs <- apply(4, kt.LogCommit, commitData(1, 2, 1)) }()
		}
		err1, err2 := <-errs, <-errs
		if err1 == nil {
			err1, err2 = err2, err1
		}
		So(err1, ShouldWrap, kt.ErrInvalidLog)
		So(err2, ShouldBeNil)

		// The node stops while a log waits for another one, and while a log is on the way to the queue
		waiting := make(chan error)
		go func() { waiting <- apply(7, kt.LogCommit, commitData(3, 6, 3)) }()
		for fetches.calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		handler.decoded = func() { _ = rt.Shutdown() }
		So(apply(5, kt.LogCommit, commitData(3, 4, 2)), ShouldWrap, kt.ErrStopped)
		So(<-waiting, ShouldWrap, kt.ErrStopped)
		time.Sleep(50 * time.Millisecond)
		calls := fetches.calls.Load()
		time.Sleep(100 * time.Millisecond)
		So(fetches.calls.Load(), ShouldEqual, calls)
		So(handler.requests, ShouldResemble, []string{"a at 0, leader false", "b at 1, leader false"})
	})
	Convey("test write while the leader is stopped", t, func() {
		leader := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		peers := &proto.Peers{PeersHeader: proto.PeersHeader{Leader: leader, Servers: []proto.NodeID{leader}}}
		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		So(peers.Sign(privKey), ShouldBeNil)
		// write stops the leader, or only closes its log, at the point that at chooses.
		write := func(executed int, at func(h *recorder, w *hookedWal, rt *kayak.Runtime, mem *kl.MemWal)) {
			handler, mem := &recorder{}, kl.NewMemWal()
			wal := &hookedWal{Wal: mem}
			rt, err := kayak.NewRuntime(&kt.RuntimeConfig{
				Handler: handler, Peers: peers, Wal: wal, NodeID: leader, PrepareTimeout: time.Second,
			})
			So(err, ShouldBeNil)
			So(rt.Start(), ShouldBeNil)
			defer func() { _ = rt.Shutdown() }()
			at(handler, wal, rt, mem)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _, err = rt.Apply(ctx, "a")
			So(err, ShouldWrap, kt.ErrStopped)
			So(handler.requests, ShouldHaveLength, executed)
		}
		// Before the prepare log
		write(0, func(h *recorder, _ *hookedWal, rt *kayak.Runtime, mem *kl.MemWal) {
			h.checked = func() {
				_ = rt.Shutdown()
				mem.Close()
			}
		})
		// Before the commit queue
		write(0, func(_ *recorder, w *hookedWal, rt *kayak.Runtime, _ *kl.MemWal) {
			w.written = func() { _ = rt.Shutdown() }
		})
		// The log is closed after the prepare log, so the request runs, but gets no commit log
		write(1, func(_ *recorder, w *hookedWal, _ *kayak.Runtime, mem *kl.MemWal) { w.written = mem.Close })
	})
}

func BenchmarkRuntime(b *testing.B) {
	Convey("runtime test", b, func(c C) {
		log.SetLevel(log.FatalLevel)
		f, err := os.OpenFile("test.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		So(err, ShouldBeNil)
		log.SetOutput(f)
		defer f.Close()

		db1, err := newSQLiteStorage("test1.db")
		So(err, ShouldBeNil)
		defer func() {
			db1.Close()
			os.Remove("test1.db")
		}()
		db2, err := newSQLiteStorage("test2.db")
		So(err, ShouldBeNil)
		defer func() {
			db2.Close()
			os.Remove("test2.db")
		}()

		node1 := proto.NodeID("000005aa62048f85da4ae9698ed59c14ec0d48a88a07c15a32265634e7e64ade")
		node2 := proto.NodeID("000005f4f22c06f76c43c4f48d5a7ec1309cc94030cbf9ebae814172884ac8b5")

		peers := &proto.Peers{
			PeersHeader: proto.PeersHeader{
				Leader: node1,
				Servers: []proto.NodeID{
					node1,
					node2,
				},
			},
		}

		privKey, _, err := asymmetric.GenSecp256k1KeyPair()
		So(err, ShouldBeNil)
		err = peers.Sign(privKey)
		So(err, ShouldBeNil)

		wal1 := kl.NewMemWal()
		defer wal1.Close()
		cfg1 := &kt.RuntimeConfig{
			Handler:          db1,
			PrepareThreshold: 1.0,
			CommitThreshold:  0.0,
			PrepareTimeout:   time.Second,
			CommitTimeout:    10 * time.Second,
			LogWaitTimeout:   10 * time.Second,
			Peers:            peers,
			Wal:              wal1,
			NodeID:           node1,
			ServiceName:      "Test",
			ApplyMethodName:  "Apply",
		}
		rt1, err := kayak.NewRuntime(cfg1)
		So(err, ShouldBeNil)

		wal2 := kl.NewMemWal()
		defer wal2.Close()
		cfg2 := &kt.RuntimeConfig{
			Handler:          db2,
			PrepareThreshold: 1.0,
			CommitThreshold:  0.0,
			PrepareTimeout:   time.Second,
			CommitTimeout:    10 * time.Second,
			LogWaitTimeout:   10 * time.Second,
			Peers:            peers,
			Wal:              wal2,
			NodeID:           node2,
			ServiceName:      "Test",
			ApplyMethodName:  "Apply",
		}
		rt2, err := kayak.NewRuntime(cfg2)
		So(err, ShouldBeNil)

		m := newFakeMux()
		fs1 := newFakeService(rt1)
		m.register(node1, fs1)
		fs2 := newFakeService(rt2)
		m.register(node2, fs2)

		fakeCaller2Node1 := newFakeCaller(m, node2, node1)
		fakeCaller2Node2 := newFakeCaller(m, node1, node2)
		rt1.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node2
		}
		rt1.TrackerNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node2
		}
		rt2.WaiterNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node1
		}
		rt2.TrackerNewCallerFunc = func(proto.NodeID) kayak.Caller {
			return fakeCaller2Node1
		}

		err = rt1.Start()
		So(err, ShouldBeNil)
		defer rt1.Shutdown()

		err = rt2.Start()
		So(err, ShouldBeNil)
		defer rt2.Shutdown()

		q1 := &queryStructure{
			Queries: []storage.Query{
				{Pattern: "CREATE TABLE IF NOT EXISTS test (t1 text, t2 text, t3 text)"},
			},
		}
		So(err, ShouldBeNil)

		r1 := RandStringRunes(333)
		r2 := RandStringRunes(333)
		r3 := RandStringRunes(333)

		q2 := &queryStructure{
			Queries: []storage.Query{
				{
					Pattern: "INSERT INTO test (t1, t2, t3) VALUES(?, ?, ?)",
					Args: []sql.NamedArg{
						sql.Named("", r1),
						sql.Named("", r2),
						sql.Named("", r3),
					},
				},
			},
		}

		rt1.Apply(context.Background(), q1)
		rt2.Apply(context.Background(), q2)
		rt1.Apply(context.Background(), q2)
		db1.Query(context.Background(), []storage.Query{
			{Pattern: "SELECT * FROM test"},
		})

		b.ResetTimer()

		var count uint64
		atomic.StoreUint64(&count, 1)

		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				atomic.AddUint64(&count, 1)
				q := &queryStructure{
					Queries: []storage.Query{
						{
							Pattern: "INSERT INTO test (t1, t2, t3) VALUES(?, ?, ?)",
							Args: []sql.NamedArg{
								sql.Named("", r1),
								sql.Named("", r2),
								sql.Named("", r3),
							},
						},
					},
				}
				_ = err
				//c.So(err, ShouldBeNil)

				_, _, err = rt1.Apply(context.Background(), q)
				//c.So(err, ShouldBeNil)
			}
		})

		b.StopTimer()

		total := atomic.LoadUint64(&count)
		_, _, d1, _ := db1.Query(context.Background(), []storage.Query{
			{Pattern: "SELECT COUNT(1) FROM test"},
		})
		So(d1, ShouldHaveLength, 1)
		So(d1[0], ShouldHaveLength, 1)
		_ = total
		//So(fmt.Sprint(d1[0][0]), ShouldEqual, fmt.Sprint(total))

		//_, _, d2, _ := db2.Query(context.Background(), []storage.Query{
		//	{Pattern: "SELECT COUNT(1) FROM test"},
		//})
		//So(d2, ShouldHaveLength, 1)
		//So(d2[0], ShouldHaveLength, 1)
		//So(fmt.Sprint(d2[0][0]), ShouldResemble, fmt.Sprint(total))

		b.StartTimer()
	})
}
