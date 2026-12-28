/*
 * Copyright 2026 The CovenantSQL Authors.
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

package config

import (
	"strings"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestValidate(t *testing.T) {
	Convey("A login of an admin lasts at least a second", t, func() {
		c := &Config{
			ListenAddr: "127.0.0.1:0",
			Storage:    &StorageConfig{DatabaseID: "proxy.db"},
			AdminAuth: &AdminAuthConfig{
				OAuthExpires:  time.Second,
				AdminPassword: "password",
				AdminProjects: []string{strings.Repeat("0", 64)},
			},
			UserAuth: &UserAuthConfig{Providers: []string{"github"}},
		}
		So(c.Validate(), ShouldBeNil)
		c.AdminAuth.OAuthExpires--
		So(c.Validate(), ShouldNotBeNil)
	})
}
