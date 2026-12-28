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
	"net/http"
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
		mode, w, errW := gin.Mode(), gin.DefaultWriter, gin.DefaultErrorWriter
		gin.SetMode(gin.DebugMode) // the default outside of tests
		gin.DefaultWriter, gin.DefaultErrorWriter = &out, &out
		defer func() {
			gin.SetMode(mode)
			gin.DefaultWriter, gin.DefaultErrorWriter = w, errW
		}()

		server, stop, err := initServer(&config.Config{Storage: &config.StorageConfig{
			UseLocalDatabase: true,
			DatabaseID:       filepath.Join(t.TempDir(), "proxy.db"),
		}})
		So(err, ShouldBeNil)
		defer stop()

		server.Handler.(*gin.Engine).GET("/panic", func(*gin.Context) { panic("test") })
		get := func(path string, status int) string {
			out.Reset()
			req := httptest.NewRequest("GET", path+"?token=secret", nil)
			req.Header.Set("X-CQL-Token", "secret")
			w := httptest.NewRecorder()
			server.Handler.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, status)
			return out.String()
		}

		log := get("/v3/admin/userinfo", http.StatusForbidden)
		So(log, ShouldContainSubstring, `"/v3/admin/userinfo"`)
		So(log, ShouldNotContainSubstring, "secret")

		// to the path without the slash
		So(get("/v3/admin/userinfo/", http.StatusMovedPermanently), ShouldNotContainSubstring, "secret")

		log = get("/panic", http.StatusInternalServerError)
		So(log, ShouldContainSubstring, "panic recovered")
		So(log, ShouldNotContainSubstring, "secret")
	})
}
