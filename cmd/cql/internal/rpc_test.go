/*
 * Copyright 2027 The CovenantSQL Authors.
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

package internal

import (
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	pi "github.com/CovenantSQL/CovenantSQL/blockproducer/interfaces"
	"github.com/CovenantSQL/CovenantSQL/types"
)

func TestTxNonce(t *testing.T) {
	Convey("The nonce of every transaction that has one is found", t, func() {
		for _, tx := range []pi.Transaction{
			&types.Transfer{},
			&types.CreateDatabase{},
			&types.ProvideService{},
			&types.UpdatePermission{},
			&types.UpdatePermission{UpdatePermissionHeader: types.UpdatePermissionHeader{
				Permission: types.UserPermissionFromRole(types.Read),
			}},
			&types.IssueKeys{},
			&types.UpdateBilling{},
		} {
			nonce := txNonce(tx)
			So(nonce.IsValid(), ShouldBeTrue)
			nonce.SetUint(7)
			So(tx.GetAccountNonce(), ShouldEqual, pi.AccountNonce(7))
		}
	})
	Convey("A base account and a missing transaction have no nonce", t, func() {
		So(txNonce(&types.BaseAccount{}).IsValid(), ShouldBeFalse)
		So(txNonce(nil).IsValid(), ShouldBeFalse)
	})
}
