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
	"bytes"
	"path/filepath"
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/client"
	"github.com/CovenantSQL/CovenantSQL/proto"
)

func TestCreateJSON(t *testing.T) {
	// no config, so that a create that is not refused ends there
	oldConfig, oldStatus := configFile, exitStatus
	configFile = filepath.Join(t.TempDir(), "config.yaml")
	defer func() { configFile, exitStatus, meta = oldConfig, oldStatus, client.ResourceMeta{} }()
	var out bytes.Buffer
	defer ConsoleLog.SetOutput(ConsoleLog.Out)
	ConsoleLog.SetOutput(&out)

	Convey("A wrong value is refused under the old keys too", t, func() {
		for _, s := range []string{`"target-miners":["e"]`, `"TargetMiners":["e"]`, `"encrypt-key":1`, `"EncryptionKey":1`} {
			exitStatus, meta = 0, client.ResourceMeta{}
			runCreate(CmdCreate, []string{`{"node":2,` + s + `}`})
			So(exitStatus, ShouldEqual, 1)
		}
	})
	Convey("An unknown key and data after the object are refused", t, func() {
		for _, s := range []string{`{"node":2,"encryption-key":"key"}`, `{"node":2} {"encrypt-key":"key"}`, `{"node":2}}`} {
			exitStatus, meta = 0, client.ResourceMeta{}
			runCreate(CmdCreate, []string{s})
			So(exitStatus, ShouldEqual, 1)
		}
	})
	Convey("The keys of both types are read, and the old one wins", t, func() {
		out.Reset()
		meta = client.ResourceMeta{}
		runCreate(CmdCreate, []string{`{"EncryptionKey":"key","encrypt-key":"","EVENTUAL-CONSISTENCY":true,
			"node":0,"space":4,"memory":5,"GasPrice":2}`})
		So(out.String(), ShouldContainSubstring, "request node count") // all keys were accepted
		So(meta, ShouldResemble, client.ResourceMeta{
			Space:                  4,
			Memory:                 5,
			EncryptionKey:          "key",
			UseEventualConsistency: true,
			GasPrice:               2,
		})
	})
	Convey("The old keys are read", t, func() {
		out.Reset()
		meta = client.ResourceMeta{}
		miner := proto.AccountAddress{1}
		runCreate(CmdCreate, []string{`{"TargetMiners":["` + miner.String() + `"],"Node":0,"Space":4,"Memory":5,"LoadAvgPerCPU":1.5,
			"EncryptionKey":"key","UseEventualConsistency":true,"ConsistencyLevel":0.5,"IsolationLevel":1,
			"GasPrice":2,"AdvancePayment":3}`})
		So(out.String(), ShouldContainSubstring, "request node count") // all keys were accepted
		So(meta, ShouldResemble, client.ResourceMeta{
			TargetMiners:           []proto.AccountAddress{miner},
			Space:                  4,
			Memory:                 5,
			LoadAvgPerCPU:          1.5,
			EncryptionKey:          "key",
			UseEventualConsistency: true,
			ConsistencyLevel:       0.5,
			IsolationLevel:         1,
			GasPrice:               2,
			AdvancePayment:         3,
		})
	})
}
