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

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/crypto/verifier"
	kl "github.com/CovenantSQL/CovenantSQL/kayak/wal"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
	xs "github.com/CovenantSQL/CovenantSQL/xenomint/sqlite"
)

func TestDBMS(t *testing.T) {
	Convey("test dbms", t, func() {
		var err error
		var server *rpc.Server
		var cleanup func()
		cleanup, server, err = initNode()
		So(err, ShouldBeNil)

		var (
			privateKey *asymmetric.PrivateKey
			publicKey  *asymmetric.PublicKey
		)
		privateKey, err = kms.GetLocalPrivateKey()
		So(err, ShouldBeNil)
		publicKey = privateKey.PubKey()

		var rootDir string
		rootDir, err = os.MkdirTemp("", "dbms_test_")
		So(err, ShouldBeNil)

		cfg := &DBMSConfig{
			RootDir:       rootDir,
			Server:        server,
			MaxReqTimeGap: time.Second * 5,
		}

		var dbms *DBMS
		dbms, err = NewDBMS(cfg)
		So(err, ShouldBeNil)

		// init
		dbms.Init()
		dbms.busService.Stop()

		// add database
		var req *types.UpdateService
		var res types.UpdateServiceResponse
		var peers *proto.Peers
		var block *types.Block
		var nodeID proto.NodeID

		nodeID, err = kms.GetLocalNodeID()

		dbAddr := proto.AccountAddress(hash.HashH([]byte(rootDir))) // see testDatabaseID
		dbID := dbAddr.DatabaseID()
		dbAddr2 := proto.AccountAddress(hash.HashH([]byte{'a', 'b'}))
		dbID2 := dbAddr2.DatabaseID()
		userAddr, err := crypto.PubKeyHash(publicKey)
		So(err, ShouldBeNil)

		// create sqlchain block
		block, err = types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)

		// get peers
		peers, err = getPeers(1)
		So(err, ShouldBeNil)

		// call with no BP privilege
		req = new(types.UpdateService)
		req.Header.Op = types.CreateDB
		req.Header.Instance = types.ServiceInstance{
			DatabaseID:   dbID,
			Peers:        peers,
			GenesisBlock: block,
		}
		err = req.Sign(privateKey)
		So(err, ShouldBeNil)

		var seqNo uint64

		Convey("with bp privilege", func() {
			// send update again
			err = testRequest(route.DBSDeploy, req, &res)
			So(err, ShouldBeNil)

			Convey("query should fail", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

				// sending read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())
			})

			// grant write and read permission
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: types.UserPermissionFromRole(types.ReadWrite), Status: types.Normal})
			So(err, ShouldBeNil)
			userState, ok := dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.ReadWrite)
			So(userState.Status, ShouldEqual, types.Normal)

			Convey("success write and read", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, 0)

				// sending read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, uint64(1))
				So(queryRes.Payload.Columns, ShouldResemble, []string{"test"})
				So(queryRes.Payload.DeclTypes, ShouldResemble, []string{"INT"})
				So(queryRes.Payload.Rows, ShouldNotBeEmpty)
				So(queryRes.Payload.Rows[0].Values, ShouldNotBeEmpty)
				So(queryRes.Payload.Rows[0].Values[0], ShouldEqual, 1)

				// sending read ack
				var ack *types.Ack
				ack, err = buildAck(queryRes)
				So(err, ShouldBeNil)

				var ackRes types.AckResponse
				err = testRequest(route.DBSAck, ack, &ackRes)
				So(err, ShouldBeNil)

				_, _, _, err = dbms.observerFetchBlock(dbID2, nodeID, 1)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())
				_, _, _, err = dbms.observerFetchBlock(dbID, nodeID, 1)
				So(err, ShouldBeNil)

				// revoke write permission
				err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
					&types.PermStat{Permission: types.UserPermissionFromRole(types.Read), Status: types.Normal})
				userState, ok := dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
				So(ok, ShouldBeTrue)
				So(userState.Permission, ShouldNotBeNil)
				So(userState.Permission.Role, ShouldEqual, types.Read)
				So(userState.Status, ShouldEqual, types.Normal)

				Convey("success reading and fail to write", func() {
					// sending write query
					var writeQuery *types.Request
					var queryRes *types.Response
					writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
						1, atomic.AddUint64(&seqNo, 1),
						dbID, []string{
							"insert into test values(1)",
						})
					So(err, ShouldBeNil)

					err = testRequest(route.DBSQuery, writeQuery, &queryRes)
					So(err, ShouldNotBeNil)
					So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

					// sending read query
					var readQuery *types.Request
					readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
						1, atomic.AddUint64(&seqNo, 1),
						dbID, []string{
							"select * from test",
						})
					So(err, ShouldBeNil)

					err = testRequest(route.DBSQuery, readQuery, &queryRes)
					So(err, ShouldBeNil)

					_, _, _, err = dbms.observerFetchBlock(dbID, nodeID, 1)
					So(err, ShouldBeNil)
				})

				// grant write only permission
				err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
					&types.PermStat{Permission: types.UserPermissionFromRole(types.Write), Status: types.Normal})
				userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
				So(ok, ShouldBeTrue)
				So(userState.Permission, ShouldNotBeNil)
				So(userState.Permission.Role, ShouldEqual, types.Write)
				So(userState.Status, ShouldEqual, types.Normal)

				Convey("success writing and failed to read", func() {
					// sending read query
					var readQuery *types.Request
					var queryRes *types.Response
					readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
						1, atomic.AddUint64(&seqNo, 1),
						dbID, []string{
							"select * from test",
						})
					So(err, ShouldBeNil)

					err = testRequest(route.DBSQuery, readQuery, &queryRes)
					So(err, ShouldNotBeNil)
					So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

					// sending write query
					var writeQuery *types.Request
					writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
						1, atomic.AddUint64(&seqNo, 1),
						dbID, []string{
							"insert into test values(1)",
						})
					So(err, ShouldBeNil)

					err = testRequest(route.DBSQuery, writeQuery, &queryRes)
					So(err, ShouldBeNil)
					So(queryRes.Header.RowCount, ShouldEqual, 0)
				})
			})

			Convey("query should be signed by the user it names", func() {
				// writes with eventual consistency don't go through kayak, which checks the signature
				req.Header.Instance.DatabaseID = dbID2
				req.Header.Instance.ResourceMeta.UseEventualConsistency = true
				err = req.Sign(privateKey)
				So(err, ShouldBeNil)
				err = testRequest(route.DBSDeploy, req, &res)
				So(err, ShouldBeNil)

				// the user is not the node that sends the queries, as with cql-proxy
				var user proto.AccountAddress
				userKey, userPubKey, err := asymmetric.GenSecp256k1KeyPair()
				So(err, ShouldBeNil)
				user, err = crypto.PubKeyHash(userPubKey)
				So(err, ShouldBeNil)
				err = dbms.UpdatePermission(dbID2, user,
					&types.PermStat{Permission: types.UserPermissionFromRole(types.ReadWrite), Status: types.Normal})
				So(err, ShouldBeNil)

				for _, queryType := range []types.QueryType{types.WriteQuery, types.ReadQuery} {
					// each query is signed by the node first
					var queries [3]*types.Request
					for i := range queries {
						queries[i], err = buildQueryWithDatabaseID(queryType,
							1, atomic.AddUint64(&seqNo, 1), dbID2, []string{"select 1"})
						So(err, ShouldBeNil)
					}
					var queryRes *types.Response

					// signed by the user
					err = queries[0].Sign(userKey)
					So(err, ShouldBeNil)
					err = testRequest(route.DBSQuery, queries[0], &queryRes)
					So(err, ShouldBeNil)

					// signed by the node
					queries[1].Header.Signee = userPubKey
					err = testRequest(route.DBSQuery, queries[1], &queryRes)
					So(err, ShouldNotBeNil)
					So(err.Error(), ShouldContainSubstring, verifier.ErrSignatureNotMatch.Error())

					// changed after the user signed it
					err = queries[2].Sign(userKey)
					So(err, ShouldBeNil)
					queries[2].Payload.Queries[0].Pattern = "select 2"
					err = testRequest(route.DBSQuery, queries[2], &queryRes)
					So(err, ShouldNotBeNil)
					So(err.Error(), ShouldContainSubstring, verifier.ErrHashValueNotMatch.Error())
				}
			})

			// grant invalid permission
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: types.UserPermissionFromRole(types.Void), Status: types.Normal})
			So(err, ShouldBeNil)
			userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.Void)
			So(userState.Status, ShouldEqual, types.Normal)

			Convey("invalid permission query should fail", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

				// sending read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

				_, _, _, err = dbms.observerFetchBlock(dbID, nodeID, 1)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())
			})

			// grant admin permission but in arrears
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: types.UserPermissionFromRole(types.Admin), Status: types.Arrears})
			So(err, ShouldBeNil)
			userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.Admin)
			So(userState.Status, ShouldEqual, types.Arrears)

			Convey("arrears query should fail", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())

				// sending read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err.Error(), ShouldContainSubstring, ErrPermissionDeny.Error())
			})

			// switch user to normal
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: types.UserPermissionFromRole(types.Admin), Status: types.Normal})
			So(err, ShouldBeNil)
			userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.Admin)
			So(userState.Status, ShouldEqual, types.Normal)

			Convey("can send read and write queries", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, 0)

				// sending read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, uint64(1))
				So(queryRes.Payload.Columns, ShouldResemble, []string{"test"})
				So(queryRes.Payload.DeclTypes, ShouldResemble, []string{"INT"})
				So(queryRes.Payload.Rows, ShouldNotBeEmpty)
				So(queryRes.Payload.Rows[0].Values, ShouldNotBeEmpty)
				So(queryRes.Payload.Rows[0].Values[0], ShouldEqual, 1)

				// sending read ack
				var ack *types.Ack
				ack, err = buildAck(queryRes)
				So(err, ShouldBeNil)

				var ackRes types.AckResponse
				err = testRequest(route.DBSAck, ack, &ackRes)
				So(err, ShouldBeNil)
			})

			// enforce query pattern regulations
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: &types.UserPermission{
					Role: types.Admin,
					Patterns: []string{
						"create table test (test int)",
						"SELECT 1",
						"INSERT INTO TEST VALUES(1)",
					},
				}, Status: types.Normal})
			So(err, ShouldBeNil)
			userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.Admin)
			So(userState.Permission.Patterns, ShouldHaveLength, 3)

			Convey("query patterns restrictions", func() {
				var writeQuery *types.Request
				var queryRes *types.Response

				// sending allowed write query
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"create table test (test int)",
						"INSERT INTO TEST VALUES(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, 0)

				// sending allowed read query
				var readQuery *types.Request
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"SELECT 1",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err, ShouldBeNil)
				So(queryRes.Header.RowCount, ShouldEqual, uint64(1))
				So(queryRes.Payload.Rows, ShouldHaveLength, 1)
				So(queryRes.Payload.Rows[0].Values, ShouldHaveLength, 1)
				So(queryRes.Payload.Rows[0].Values[0], ShouldEqual, 1)

				// sending disallowed write query
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)
				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldNotBeNil)

				// sending disallowed write query mixed with valid write query
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"INSERT INTO TEST VALUES(1)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)
				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldNotBeNil)

				// sending disallowed read query
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"select * from test",
					})
				So(err, ShouldBeNil)
				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err, ShouldNotBeNil)

				// sending disallowed read query
				readQuery, err = buildQueryWithDatabaseID(types.ReadQuery,
					1, atomic.AddUint64(&seqNo, 1),
					dbID, []string{
						"SELECT 1",
						"select * from test",
					})
				So(err, ShouldBeNil)
				err = testRequest(route.DBSQuery, readQuery, &queryRes)
				So(err, ShouldNotBeNil)
			})

			// set back permission object
			err = dbms.UpdatePermission(dbAddr.DatabaseID(), userAddr,
				&types.PermStat{Permission: types.UserPermissionFromRole(types.Admin), Status: types.Normal})
			So(err, ShouldBeNil)
			userState, ok = dbms.busService.RequestPermStat(dbAddr.DatabaseID(), userAddr)
			So(ok, ShouldBeTrue)
			So(userState.Permission, ShouldNotBeNil)
			So(userState.Permission.Role, ShouldEqual, types.Admin)
			So(userState.Status, ShouldEqual, types.Normal)

			Convey("query non-existent database", func() {
				// sending write query
				var writeQuery *types.Request
				var queryRes *types.Response
				writeQuery, err = buildQueryWithDatabaseID(types.WriteQuery,
					1, atomic.AddUint64(&seqNo, 1),
					proto.DatabaseID("db_not_exists"), []string{
						"create table test (test int)",
						"insert into test values(1)",
					})
				So(err, ShouldBeNil)

				err = testRequest(route.DBSQuery, writeQuery, &queryRes)
				So(err, ShouldNotBeNil)
			})

			Convey("update peers", func() {
				// update database
				peers, err = getPeers(2)
				So(err, ShouldBeNil)

				req = new(types.UpdateService)
				req.Header.Op = types.UpdateDB
				req.Header.Instance = types.ServiceInstance{
					DatabaseID: dbID,
					Peers:      peers,
				}
				err = req.Sign(privateKey)
				So(err, ShouldBeNil)

				err = testRequest(route.DBSDeploy, req, &res)
				So(err, ShouldBeNil)
			})

			Convey("drop database before shutdown", func() {
				// drop database
				req = new(types.UpdateService)
				req.Header.Op = types.DropDB
				req.Header.Instance = types.ServiceInstance{
					DatabaseID: dbID,
				}
				err = req.Sign(privateKey)
				So(err, ShouldBeNil)

				err = testRequest(route.DBSDeploy, req, &res)
				So(err, ShouldBeNil)

				// shutdown
				dbms.Shutdown()
			})
		})

		Reset(func() {
			// shutdown
			dbms.Shutdown()

			// cleanup
			os.RemoveAll(rootDir)
			cleanup()
		})
	})
}

// profileBPService is a block producer that serves the last block, but none of those before it.
type profileBPService struct {
	sync.Mutex
	requests int
	count    uint32
	profiles []*types.SQLChainProfile
	err      error
}

func (s *profileBPService) FetchLastIrreversibleBlock(
	req *types.FetchLastIrreversibleBlockReq, resp *types.FetchLastIrreversibleBlockResp) error {
	s.Lock()
	defer s.Unlock()
	s.requests++
	resp.Block, resp.Count, resp.SQLChains = &types.BPBlock{}, s.count, s.profiles
	return s.err
}

func (s *profileBPService) set(
	count uint32, err error, profiles ...*types.SQLChainProfile) (requests int) {
	s.Lock()
	defer s.Unlock()
	s.count, s.err, s.profiles = count, err, profiles
	return s.requests
}

// update changes the answer and waits until the miner has handled it.
func (s *profileBPService) update(count uint32, err error, profiles ...*types.SQLChainProfile) {
	for before, now := s.set(count, err, profiles...), 0; now < before+2; {
		time.Sleep(10 * time.Millisecond)
		s.Lock()
		now = s.requests
		s.Unlock()
	}
}

func TestSyncDatabases(t *testing.T) {
	Convey("Given a miner and the profile of a database", t, func() {
		cleanup, server, err := initNode()
		So(err, ShouldBeNil)
		conf.GConf.ChainBusPeriod = 50 * time.Millisecond
		bp := &profileBPService{}
		So(server.RegisterService(route.BlockProducerRPCName, bp), ShouldBeNil)

		pubKey, err := kms.GetLocalPublicKey()
		So(err, ShouldBeNil)
		addr, err := crypto.PubKeyHash(pubKey)
		So(err, ShouldBeNil)
		nodeID, err := kms.GetLocalNodeID()
		So(err, ShouldBeNil)
		genesis, err := types.CreateRandomBlock(rootHash, true)
		So(err, ShouldBeNil)
		encodedGenesis, err := utils.EncodeMsgPack(genesis)
		So(err, ShouldBeNil)
		dbID := proto.FromAccountAndNonce(addr, uint32(time.Now().UnixNano()))
		profile := func(billingHeight uint32) *types.SQLChainProfile {
			return &types.SQLChainProfile{
				ID:                dbID,
				LastUpdatedHeight: billingHeight,
				Miners:            []*types.MinerInfo{{Address: addr, NodeID: nodeID}},
				Users: []*types.SQLChainUser{
					{Address: addr, Permission: types.UserPermissionFromRole(types.Admin), Status: types.Normal},
				},
				EncodedGenesis: encodedGenesis.Bytes(),
			}
		}

		rootDir := t.TempDir()
		created := make(chan struct{}, 10)
		var dbms *DBMS
		start := func() {
			dbms, err = NewDBMS(&DBMSConfig{
				RootDir:          rootDir,
				Server:           rpc.NewServer(),
				MaxReqTimeGap:    time.Minute,
				OnCreateDatabase: func() { created <- struct{}{} },
			})
			So(err, ShouldBeNil)
			dbms.Init()
		}
		var seqNo uint64
		send := func(queryType types.QueryType, patterns ...string) (*types.Response, error) {
			seqNo++
			req, err := buildQueryWithDatabaseID(queryType, 1, seqNo, dbID, patterns)
			So(err, ShouldBeNil)
			return dbms.Query(req)
		}
		query := func(pattern string) error {
			_, err := send(types.ReadQuery, pattern)
			return err
		}
		Reset(func() {
			dbms.Shutdown()
			cleanup()
		})

		Convey("It should follow the profiles without the blocks between two answers", func() {
			start()
			bp.update(2, nil, profile(0))
			So(query("SELECT 1"), ShouldBeNil)
			<-created

			bp.update(4, errors.New("unavailable"))
			So(query("SELECT 1"), ShouldBeNil)

			bp.update(6, nil, profile(77))
			bp.update(4, nil, profile(0)) // an older answer
			dbms.busService.Stop()
			db, ok := dbms.getMeta(dbID)
			So(ok, ShouldBeTrue)
			chain := reflect.ValueOf(db.chain).Elem()
			So(chain.FieldByName("rt").Elem().FieldByName("lastBillingHeight").Int(), ShouldEqual, 77)
			So(created, ShouldBeEmpty)
		})

		Convey("It should not report a database that runs since the start", func() {
			bp.set(2, nil, profile(0))
			start()
			So(query("SELECT 1"), ShouldBeNil)
			bp.update(2, nil, profile(0))
			So(created, ShouldBeEmpty)
		})

		Convey("It should start when the first request fails and open its databases later", func() {
			bp.set(2, nil, profile(0))
			start()
			_, err := send(types.WriteQuery, "CREATE TABLE kept (v INT)", "INSERT INTO kept VALUES (7)")
			So(err, ShouldBeNil)
			dbms.Shutdown()

			bp.set(2, errors.New("unavailable"))
			start()
			So(query("SELECT 1"), ShouldNotBeNil)
			bp.set(2, nil, profile(0))
			for i := 0; i < 100 && query("SELECT 1") != nil; i++ {
				time.Sleep(50 * time.Millisecond)
			}
			resp, err := send(types.ReadQuery, "SELECT v FROM kept")
			So(err, ShouldBeNil)
			So(resp.Payload.Rows, ShouldResemble, []types.ResponseRow{{Values: []interface{}{int64(7)}}})
		})

		Convey("It should keep the data of a database that cannot be opened and try it again", func() {
			dataDir := filepath.Join(rootDir, string(dbID))
			So(os.Mkdir(dataDir, 0755), ShouldBeNil)
			strg, err := xs.NewSqlite(filepath.Join(dataDir, StorageFileName))
			So(err, ShouldBeNil)
			_, err = strg.Writer().Exec("CREATE TABLE kept (v INT)")
			So(err, ShouldBeNil)
			So(strg.Close(), ShouldBeNil)
			lock, err := kl.NewLevelDBWal(filepath.Join(dataDir, KayakWalFileName))
			So(err, ShouldBeNil)

			bp.set(2, nil, profile(0))
			start()
			bp.update(2, nil, profile(0))
			So(query("SELECT v FROM kept"), ShouldEqual, ErrNotExists)

			lock.Close()
			bp.update(2, nil, profile(0))
			So(query("SELECT v FROM kept"), ShouldBeNil)
		})
	})
}

func testRequest(method route.RemoteFunc, req interface{}, response interface{}) (err error) {
	// get node id
	var nodeID proto.NodeID
	if nodeID, err = kms.GetLocalNodeID(); err != nil {
		return
	}

	return rpc.NewCaller().CallNode(nodeID, method.String(), req, response)
}
