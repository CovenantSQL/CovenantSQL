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
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	rpc "github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
	"github.com/CovenantSQL/CovenantSQL/utils/log"
)

// BusService keeps the profiles of the databases of this miner as the main chain has them.
type BusService struct {
	caller *rpc.Caller

	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc

	checkInterval time.Duration
	localAddress  proto.AccountAddress
	blockCount    uint32 // the block count of the last answer of the block producer

	lock             sync.RWMutex // a lock for the map
	sqlChainProfiles map[proto.DatabaseID]*types.SQLChainProfile
	sqlChainState    map[proto.DatabaseID]map[proto.AccountAddress]*types.PermStat
}

// NewBusService creates a new chain bus instance.
func NewBusService(
	ctx context.Context, addr proto.AccountAddress, checkInterval time.Duration) (_ *BusService,
) {
	ctd, ccl := context.WithCancel(ctx)
	bs := &BusService{
		wg:            sync.WaitGroup{},
		caller:        rpc.NewCaller(),
		ctx:           ctd,
		cancel:        ccl,
		checkInterval: checkInterval,
		localAddress:  addr,
	}
	// State initialization: no profiles if the block producer does not answer
	profiles, err := bs.requestProfiles()
	if err != nil {
		log.WithError(err).Warning("fetch database profiles failed")
	}
	bs.updateState(profiles)
	return bs
}

// GetCurrentDBMapping returns current cached db mapping.
func (bs *BusService) GetCurrentDBMapping() (dbMap map[proto.DatabaseID]*types.SQLChainProfile) {
	dbMap = make(map[proto.DatabaseID]*types.SQLChainProfile)
	bs.lock.RLock()
	defer bs.lock.RUnlock()
	for k, v := range bs.sqlChainProfiles {
		dbMap[k] = v
	}
	return
}

func (bs *BusService) updateState(profiles []*types.SQLChainProfile) {
	bs.lock.Lock()
	defer bs.lock.Unlock()
	var (
		rebuilt       = make(map[proto.DatabaseID]*types.SQLChainProfile)
		sqlchainState = make(map[proto.DatabaseID]map[proto.AccountAddress]*types.PermStat)
	)
	for _, v := range profiles {
		rebuilt[v.ID] = v
		sqlchainState[v.ID] = make(map[proto.AccountAddress]*types.PermStat)
		for _, user := range v.Users {
			sqlchainState[v.ID][user.Address] = &types.PermStat{
				Permission: user.Permission,
				Status:     user.Status,
			}
		}
	}
	bs.sqlChainProfiles = rebuilt
	bs.sqlChainState = sqlchainState
}

func (bs *BusService) pollProfiles(onUpdate func()) {
	defer bs.wg.Done()

	log.Info("start to poll database profiles")
	for {
		select {
		case <-bs.ctx.Done():
			log.Info("exit database profile polling")
			return
		case <-time.After(bs.checkInterval):
			profiles, err := bs.requestProfiles()
			if err != nil {
				log.WithError(err).Warning("fetch database profiles failed")
				continue
			}
			bs.updateState(profiles)
			onUpdate()
		}
	}
}

// requestProfiles gets the profiles of all databases of this miner at the last irreversible block.
// It refuses those of an older block than before, which a block producer has while it syncs again.
func (bs *BusService) requestProfiles() (profiles []*types.SQLChainProfile, err error) {
	var (
		bpNodeID proto.NodeID
		req      = &types.FetchLastIrreversibleBlockReq{Address: bs.localAddress}
		resp     = &types.FetchLastIrreversibleBlockResp{}
	)
	if bpNodeID, err = rpc.GetCurrentBP(); err != nil {
		return
	}
	if err = bs.caller.CallNodeWithContext(
		bs.ctx, bpNodeID, route.MCCFetchLastIrreversibleBlock.String(), req, resp,
	); err != nil {
		return
	}
	if resp.Count < bs.blockCount {
		err = fmt.Errorf("block producer went back from block %d to %d", bs.blockCount, resp.Count)
		return
	}
	bs.blockCount = resp.Count
	profiles = resp.SQLChains
	return
}

// RequestSQLProfile get specified database profile.
func (bs *BusService) RequestSQLProfile(dbID proto.DatabaseID) (p *types.SQLChainProfile, ok bool) {
	bs.lock.RLock()
	defer bs.lock.RUnlock()
	p, ok = bs.sqlChainProfiles[dbID]
	return
}

// RequestPermStat fetches permission state from bus service.
func (bs *BusService) RequestPermStat(
	dbID proto.DatabaseID, user proto.AccountAddress) (permStat *types.PermStat, ok bool,
) {
	bs.lock.RLock()
	defer bs.lock.RUnlock()
	userState, ok := bs.sqlChainState[dbID]
	if ok {
		permStat, ok = userState[user]
	}
	return
}

// Start starts a chain bus service. It calls onUpdate after each update of the profiles.
func (bs *BusService) Start(onUpdate func()) {
	bs.wg.Add(1)
	go bs.pollProfiles(onUpdate)
}

// Stop stops the chain bus service.
func (bs *BusService) Stop() {
	bs.cancel()
	bs.wg.Wait()
}
