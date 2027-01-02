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

package client

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	pi "github.com/CovenantSQL/CovenantSQL/blockproducer/interfaces"
	"github.com/CovenantSQL/CovenantSQL/crypto"
	"github.com/CovenantSQL/CovenantSQL/crypto/asymmetric"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

func TestInit(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	// test init
	Convey("test init", t, func() {
		var stopTestService func()
		var confDir string
		var err error

		stopTestService, confDir, err = startTestService()
		log.Debugf("config dir: %s", confDir)
		So(err, ShouldBeNil)
		defer stopTestService()

		// already init ed
		err = Init(filepath.Join(confDir, "config.yaml"), []byte(""))
		So(err, ShouldNotBeNil)

		// a known node with an invalid ID
		atomic.StoreUint32(&driverInitialized, 0)
		config, err := os.ReadFile(filepath.Join(confDir, "config.yaml"))
		So(err, ShouldBeNil)
		invalid := filepath.Join(confDir, "invalid.yaml")
		err = os.WriteFile(invalid, bytes.Replace(config,
			[]byte("KnownNodes:\n"), []byte("KnownNodes:\n- ID: zz\n"), 1), 0600)
		So(err, ShouldBeNil)
		err = Init(invalid, []byte(""))
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, `"zz"`)

		// fake driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)
		err = Init(filepath.Join(confDir, "config.yaml"), []byte(""))
		So(err, ShouldBeNil)

		// test loaded block producer nodes
		bps := route.GetBPs()
		So(len(bps), ShouldBeGreaterThanOrEqualTo, 1)
		//So(bps[0].ToRawNodeID().ToNodeID(), ShouldResemble, (*conf.GConf.KnownNodes)[0].ID)

		stopPeersUpdater()
	})
}

func TestDefaultInit(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	// test defaultInit
	Convey("test defaultInit", t, func() {
		var stopTestService func()
		var confDir string
		var err error

		// check and prepare ~/.cql
		homePath := utils.HomeDirExpand("~/.cql")
		if utils.Exist(homePath) {
			return
		}

		// no config err
		err = defaultInit()
		So(err, ShouldNotBeNil)

		err = os.Mkdir(homePath, 0755)
		So(err, ShouldBeNil)
		defer os.RemoveAll(homePath)

		stopTestService, confDir, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()

		// copy standalone conf
		confFile := filepath.Join(confDir, "config.yaml")
		privateKeyFile := filepath.Join(confDir, "private.key")
		homeConfig := filepath.Join(homePath, "config.yaml")
		homeKey := filepath.Join(homePath, "private.key")
		_, err = utils.CopyFile(confFile, homeConfig)
		So(err, ShouldBeNil)
		_, err = utils.CopyFile(privateKeyFile, homeKey)
		So(err, ShouldBeNil)

		// fake driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		// no err
		err = defaultInit()
		So(err, ShouldBeNil)

		// clean
		stopPeersUpdater()
		atomic.StoreUint32(&driverInitialized, 0)
	})
}

func TestCreate(t *testing.T) {
	Convey("test create", t, func() {
		var stopTestService func()
		var err error
		var dsn string

		_, dsn, err = Create(ResourceMeta{})
		So(err, ShouldEqual, ErrNotInitialized)

		// fake driver initialized
		atomic.StoreUint32(&driverInitialized, 1)
		_, dsn, err = Create(ResourceMeta{})
		So(err, ShouldNotBeNil)
		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()
		_, dsn, err = Create(ResourceMeta{})
		So(err, ShouldBeNil)
		dsnCfg, err := ParseDSN(dsn)
		So(err, ShouldBeNil)

		waitCtx, cancelWait := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancelWait()
		// should not use client.WaitDBCreation, sql.Open is not supported in this test case
		err = WaitBPDatabaseCreation(waitCtx, proto.DatabaseID(dsnCfg.DatabaseID), nil, 3*time.Second)
		So(err, ShouldResemble, context.DeadlineExceeded)

		// Calculate database ID
		var priv *asymmetric.PrivateKey
		priv, err = kms.GetLocalPrivateKey()
		So(err, ShouldBeNil)
		var addr proto.AccountAddress
		addr, err = crypto.PubKeyHash(priv.PubKey())
		So(err, ShouldBeNil)
		var dbID = string(proto.FromAccountAndNonce(addr, uint32(stubNextNonce)))

		recoveredCfg, err := ParseDSN(dsn)
		So(err, ShouldBeNil)
		So(recoveredCfg, ShouldResemble, &Config{
			DatabaseID: dbID,
			UseLeader:  true,
		})

		waitCtx2, cancelWait2 := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancelWait2()
		// should not use client.WaitDBCreation, sql.Open is not supported in this test case
		err = WaitBPDatabaseCreation(waitCtx2, proto.DatabaseID(dsnCfg.DatabaseID), nil, 3*time.Second)
		So(err, ShouldBeNil)
	})
}

func TestDrop(t *testing.T) {
	Convey("test drop", t, func() {
		var stopTestService func()
		var err error

		_, err = Drop("covenantsql://db")
		So(err, ShouldEqual, ErrNotInitialized)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()
		_, err = Drop("covenantsql://db")
		So(err, ShouldBeNil)

		_, err = Drop("invalid dsn")
		So(err, ShouldNotBeNil)
	})
}

func TestOpen(t *testing.T) {
	Convey("test Open", t, func() {
		var cqlDriver covenantSQLDriver
		var err error

		// dsn invalid
		_, err = cqlDriver.Open("invalid dsn")
		So(err, ShouldNotBeNil)

		if !utils.Exist(utils.HomeDirExpand(DefaultConfigFile)) {
			// not initialized(will run defaultInit once)
			_, err = cqlDriver.Open("covenantsql://db")
			log.Errorf("2nd time open %v", err)
			So(err, ShouldNotBeNil)
		}

		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)
	})
}

func TestOpenConcurrently(t *testing.T) {
	Convey("connections with a random follower open at the same time", t, func() {
		cleanup, _, _, err := initNode()
		So(err, ShouldBeNil)
		defer cleanup()
		dbID := proto.DatabaseID("db")
		peerList.Store(dbID, &proto.Peers{PeersHeader: proto.PeersHeader{
			Leader:  "leader",
			Servers: []proto.NodeID{"leader", "follower1", "follower2"},
		}})
		defer peerList.Delete(dbID)

		var wg sync.WaitGroup
		errs := make([]error, 100)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				conn, err := new(covenantSQLDriver).Open("covenantsql://db?use_follower=true")
				if err == nil {
					err = conn.Close()
				}
				errs[i] = err
			}()
		}
		wg.Wait()
		So(errors.Join(errs...), ShouldBeNil)
	})
}

func TestGetTokenBalance(t *testing.T) {
	Convey("test get token balance", t, func() {
		var stopTestService func()
		var err error
		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		// driver not initialized
		_, err = GetTokenBalance(types.Particle)
		So(err, ShouldEqual, ErrNotInitialized)

		// fake driver initialized
		atomic.StoreUint32(&driverInitialized, 1)
		_, err = GetTokenBalance(types.Particle)
		So(err, ShouldNotBeNil)
		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()

		var balance uint64
		balance, err = GetTokenBalance(types.Particle)

		So(err, ShouldBeNil)
		So(balance, ShouldEqual, 0)

		balance, err = GetTokenBalance(-1)

		So(err, ShouldEqual, ErrNoSuchTokenBalance)
	})
}

func TestWaitDBCreation(t *testing.T) {
	Convey("test WaitDBCreation", t, func() {
		var stopTestService func()
		var err error
		var dsn string

		err = WaitDBCreation(context.Background(), "invalid dsn")
		So(err, ShouldNotBeNil)

		// use default init but failed
		err = WaitDBCreation(context.Background(), "covenantsql://db")
		So(err, ShouldNotBeNil)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()
		defer stopPeersUpdater()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = WaitDBCreation(ctx, testDSN)
		So(err, ShouldBeNil)

		// the miner has the database of testDSN, but not the one that is created here
		_, dsn, err = Create(ResourceMeta{})
		So(err, ShouldBeNil)
		_, pubKey, err := getKeys()
		So(err, ShouldBeNil)
		addr, err := crypto.PubKeyHash(pubKey)
		So(err, ShouldBeNil)
		defer func() { stubUsers = nil }()
		other := &types.UserPermission{Role: types.ReadWrite, Patterns: []string{"SELECT 1"}}
		for _, c := range []struct {
			dsn    string
			perm   *types.UserPermission
			status types.Status
			ready  bool
		}{
			{testDSN, &types.UserPermission{Role: types.Admin}, types.Normal, true},
			{testDSN, &types.UserPermission{Role: types.Write}, types.Normal, true},
			{testDSN, &types.UserPermission{Role: types.Read}, types.Normal, true},
			{testDSN, other, types.Normal, true},
			{testDSN, &types.UserPermission{Role: types.Read, Patterns: []string{"SELECT 1"}}, types.Normal, true},
			{testDSN, other, types.UnknownStatus, false},
			{testDSN, &types.UserPermission{Role: types.Void}, types.Normal, false},
			{testDSN, &types.UserPermission{Role: types.Void, Patterns: []string{"SELECT 1"}}, types.Normal, false},
			{dsn, &types.UserPermission{Role: types.Admin}, types.Normal, false},
			{dsn, &types.UserPermission{Role: types.Read}, types.Normal, false},
			// this is the query of the check, which must return no rows, because the user would pay for them
			{dsn, &types.UserPermission{Role: types.Read, Patterns: []string{"SELECT 1 LIMIT 0"}}, types.Normal, false},
			{dsn, &types.UserPermission{Role: types.ReadWrite, Patterns: []string{"SHOW TABLES"}}, types.Normal, false},
		} {
			cfg, err := ParseDSN(c.dsn)
			So(err, ShouldBeNil)
			dbID := proto.DatabaseID(cfg.DatabaseID)
			stubUsers = []*types.SQLChainUser{
				{Address: proto.AccountAddress{1}, Permission: other, Status: types.Normal},
				{Address: addr, Permission: c.perm, Status: c.status},
			}
			if c.dsn == testDSN {
				err = testDBMS.UpdatePermission(dbID, addr, &types.PermStat{Permission: c.perm, Status: c.status})
				So(err, ShouldBeNil)
			}
			db, err := sql.Open("covenantsql", c.dsn)
			So(err, ShouldBeNil)
			timeout := time.Second
			if c.ready {
				timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			err = WaitBPDatabaseCreation(ctx, dbID, db, 100*time.Millisecond)
			cancel()
			_ = db.Close()
			if c.ready {
				So(err, ShouldBeNil)
			} else {
				So(err, ShouldWrap, context.DeadlineExceeded)
			}
		}
	})
}

func TestTransferToken(t *testing.T) {
	Convey("test TransferToken to a address", t, func() {
		var stopTestService func()
		var err error
		var user proto.AccountAddress

		// driver not initialized
		_, err = TransferToken(user, 100, types.Particle)
		So(err, ShouldEqual, ErrNotInitialized)

		// fake driver initialized
		atomic.StoreUint32(&driverInitialized, 1)
		_, err = TransferToken(user, 100, types.Particle)
		So(err, ShouldNotBeNil)
		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()

		// with mock bp, any params will be success
		txHash, err := TransferToken(user, 100, types.Particle)
		So(err, ShouldBeNil)

		ctx := context.Background()
		_, err = WaitTxConfirmation(ctx, txHash)
		So(err, ShouldBeNil)

		// the error says why the transaction is still pending
		stubTxState, stubTxReason = pi.TransactionStatePending, "insufficient balance"
		defer func() { stubTxState, stubTxReason = pi.TransactionStateConfirmed, "" }()
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err = WaitTxConfirmation(ctx, txHash)
		So(err, ShouldWrap, context.DeadlineExceeded)
		So(err.Error(), ShouldContainSubstring, stubTxReason)
	})
}

func TestUpdatePermission(t *testing.T) {
	Convey("test UpdatePermission to a address", t, func() {
		var stopTestService func()
		var err error
		var user, chain proto.AccountAddress
		var perm types.UserPermission

		// driver not initialized
		_, err = UpdatePermission(user, chain, &perm)
		So(err, ShouldEqual, ErrNotInitialized)

		// fake driver initialized
		atomic.StoreUint32(&driverInitialized, 1)
		_, err = UpdatePermission(user, chain, &perm)
		So(err, ShouldNotBeNil)
		// reset driver not initialized
		atomic.StoreUint32(&driverInitialized, 0)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()

		// with mock bp, any params will be success
		_, err = UpdatePermission(user, chain, &perm)
		So(err, ShouldBeNil)
	})
}

func TestRunPeerListUpdater(t *testing.T) {
	Convey("test peersUpdaterRunning", t, func() {
		var stopTestService func()
		var err error

		err = runPeerListUpdater()
		So(err, ShouldNotBeNil)

		stopTestService, _, err = startTestService()
		So(err, ShouldBeNil)
		defer stopTestService()

		// normal case
		err = runPeerListUpdater()
		So(err, ShouldBeNil)

		// only one goroutine will be started
		err = runPeerListUpdater()
		So(err, ShouldBeNil)

		var priv *asymmetric.PrivateKey
		priv, err = kms.GetLocalPrivateKey()
		So(err, ShouldBeNil)
		dbID := proto.DatabaseID("db")

		_, err = getPeers(dbID, priv)
		So(err, ShouldBeNil)

		time.Sleep(1 * time.Second)
		stopPeersUpdater()
	})
}
