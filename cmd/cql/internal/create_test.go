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
	"path/filepath"
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/client"
)

func TestCreateRefusesShortenedMiner(t *testing.T) {
	// no config, so that a create that is not refused ends there
	oldConfig, oldStatus := configFile, exitStatus
	configFile = filepath.Join(t.TempDir(), "config.yaml")
	defer func() { configFile, exitStatus, meta = oldConfig, oldStatus, client.ResourceMeta{} }()

	Convey("A shortened miner address in the JSON argument is refused", t, func() {
		for _, key := range []string{"target-miners", "TargetMiners"} {
			exitStatus, meta = 0, client.ResourceMeta{}
			runCreate(CmdCreate, []string{`{"node":2,"` + key + `":["e"]}`})
			So(exitStatus, ShouldEqual, 1)
		}
	})
}
