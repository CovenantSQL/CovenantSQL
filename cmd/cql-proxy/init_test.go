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

package main

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
)

func TestServerLog(t *testing.T) {
	Convey("The log has the path of a request without its query", t, func() {
		var out bytes.Buffer
		w := gin.DefaultWriter
		gin.DefaultWriter = &out
		defer func() { gin.DefaultWriter = w }()

		server, stop, err := initServer(&config.Config{Storage: &config.StorageConfig{
			UseLocalDatabase: true,
			DatabaseID:       filepath.Join(t.TempDir(), "proxy.db"),
		}})
		So(err, ShouldBeNil)
		defer stop()

		server.Handler.ServeHTTP(httptest.NewRecorder(),
			httptest.NewRequest("GET", "/v3/admin/userinfo?token=secret", nil))
		So(out.String(), ShouldContainSubstring, `"/v3/admin/userinfo"`)
		So(out.String(), ShouldNotContainSubstring, "secret")
	})
}
