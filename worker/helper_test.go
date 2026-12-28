/*
 *  Copyright 2018 The CovenantSQL Authors.
 *
 *  Licensed under the Apache License, Version 2.0 (the "License");
 *  you may not use this file except in compliance with the License.
 *  You may obtain a copy of the License at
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
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/consistent"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
)

var (
	testEventProfiles = []*types.SQLChainProfile{
		&types.SQLChainProfile{
			ID: proto.DatabaseID("111"),
			Users: []*types.SQLChainUser{
				testUser1,
			},
		},
		&types.SQLChainProfile{
			ID: proto.DatabaseID("222"),
			Users: []*types.SQLChainUser{
				testUser2,
			},
		},
		&types.SQLChainProfile{
			ID: proto.DatabaseID("333"),
			Users: []*types.SQLChainUser{
				testUser3,
			},
		},
		&types.SQLChainProfile{
			ID: proto.DatabaseID("444"),
			Users: []*types.SQLChainUser{
				testUser4,
			},
		},
	}
	testOddProfiles = []*types.SQLChainProfile{
		&types.SQLChainProfile{
			ID: proto.DatabaseID("111"),
			Users: []*types.SQLChainUser{
				testUser4,
			},
		},
		&types.SQLChainProfile{
			ID: proto.DatabaseID("222"),
			Users: []*types.SQLChainUser{
				testUser3,
			},
		},
		&types.SQLChainProfile{
			ID: proto.DatabaseID("333"),
			Users: []*types.SQLChainUser{
				testUser2,
			},
		},
	}
	testID           = proto.DatabaseID("111")
	testNotExistID   = proto.DatabaseID("not exist")
	testAddr         = proto.AccountAddress(hash.THashH([]byte{'a', 'd', 'd', 'r', '1'}))
	testNotExistAddr = proto.AccountAddress(hash.THashH([]byte{'a', 'a'}))
	testUser1        = &types.SQLChainUser{
		Address:    testAddr,
		Permission: types.UserPermissionFromRole(types.Write),
		Status:     types.Normal,
	}
	testUser2 = &types.SQLChainUser{
		Address:    testAddr,
		Permission: types.UserPermissionFromRole(types.Read),
		Status:     types.Arrears,
	}
	testUser3 = &types.SQLChainUser{
		Address:    testAddr,
		Permission: types.UserPermissionFromRole(types.Write),
		Status:     types.Reminder,
	}
	testUser4 = &types.SQLChainUser{
		Address:    testAddr,
		Permission: types.UserPermissionFromRole(types.Read),
		Status:     types.Arbitration,
	}
)

// stubBPService answers with testEventProfiles and testOddProfiles in turn.
type stubBPService struct {
	count uint32
}

func (s *stubBPService) FetchLastIrreversibleBlock(
	req *types.FetchLastIrreversibleBlockReq, resp *types.FetchLastIrreversibleBlockResp) (err error) {
	if atomic.AddUint32(&s.count, 1)%2 == 1 {
		resp.SQLChains = testEventProfiles
	} else {
		resp.SQLChains = testOddProfiles
	}
	return
}

func initNode() (cleanupFunc func(), server *rpc.Server, err error) {
	var d string
	if d, err = os.MkdirTemp("", "db_test_"); err != nil {
		return
	}
	testDatabaseID = proto.DatabaseID(hash.THashH([]byte(d)).String())

	// init conf
	_, testFile, _, _ := runtime.Caller(0)
	pubKeyStoreFile := filepath.Join(d, PubKeyStorePath)
	utils.RemoveAll(pubKeyStoreFile + "*")
	clientPubKeyStoreFile := filepath.Join(d, PubKeyStorePath+"_c")
	utils.RemoveAll(clientPubKeyStoreFile + "*")
	dupConfFile := filepath.Join(d, "config.yaml")
	confFile := filepath.Join(filepath.Dir(testFile), "../test/node_standalone/config.yaml")
	if err = utils.DupConf(confFile, dupConfFile); err != nil {
		return
	}
	privateKeyPath := filepath.Join(filepath.Dir(testFile), "../test/node_standalone/private.key")

	conf.GConf, _ = conf.LoadConfig(dupConfFile)
	// reset the once
	route.Once.Reset()
	route.InitKMS(clientPubKeyStoreFile)

	var dht *route.DHTService

	// init dht
	dht, err = route.NewDHTService(pubKeyStoreFile, new(consistent.KMSStorage), true)
	if err != nil {
		return
	}

	// init rpc
	if server, err = rpc.NewServerWithService(rpc.ServiceMap{route.DHTRPCName: dht}); err != nil {
		return
	}

	// init private key
	masterKey := []byte("")
	if err = server.InitRPCServer(conf.GConf.ListenAddr, privateKeyPath, masterKey); err != nil {
		return
	}

	// start server
	go server.Serve()

	cleanupFunc = func() {
		os.RemoveAll(d)
		server.Listener.Close()
		server.Stop()
		// clear the connection pool
		rpc.GetSessionPoolInstance().Close()
	}

	return
}
