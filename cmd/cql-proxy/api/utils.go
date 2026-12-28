/*
 * Copyright 2019 The CovenantSQL Authors.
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

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-gorp/gorp/v3"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/auth"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/task"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	"github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
)

func abortWithError(c *gin.Context, code int, err error) {
	if err != nil {
		_ = c.Error(err)
		c.AbortWithStatusJSON(code, gin.H{
			"success": false,
			"msg":     err.Error(),
		})
	}
}

func responseWithData(c *gin.Context, code int, data interface{}) {
	c.JSON(code, gin.H{
		"success": true,
		"msg":     "",
		"data":    data,
	})
}

func getSession(c *gin.Context) *model.Session {
	return c.MustGet("session").(*model.Session)
}

// injectSession loads the session of the token in the request from the first database that has it.
func injectSession(c *gin.Context, dbs ...*gorp.DbMap) {
	cookie, _ := c.Cookie("token")

	for _, token := range []string{c.GetHeader("X-CQL-Token"), cookie, c.Query("token")} {
		if token == "" {
			continue
		}

		for _, db := range dbs {
			s, err := model.GetSession(db, token)
			if err == nil {
				c.Set("session", s)
				return
			}
			if !errors.Is(err, sql.ErrNoRows) {
				// not the same as a request without a login
				_ = c.Error(err)
				abortWithError(c, http.StatusInternalServerError, ErrGetSessionFailed)
				return
			}
		}
	}

	c.Set("session", &model.Session{})
}

func getDeveloperID(c *gin.Context) int64 {
	return getSession(c).MustGetInt("developer_id")
}

func getUserID(c *gin.Context) int64 {
	return getSession(c).MustGetInt("user_id")
}

func getAdminAuth(c *gin.Context) *auth.AdminAuth {
	return c.MustGet("auth").(*auth.AdminAuth)
}

func getTaskManager(c *gin.Context) *task.Manager {
	return c.MustGet("task").(*task.Manager)
}

func getConfig(c *gin.Context) *config.Config {
	return c.MustGet("config").(*config.Config)
}

func getCurrentProject(c *gin.Context) *model.Project {
	return c.MustGet("project").(*model.Project)
}

func getCurrentProjectDB(c *gin.Context) *gorp.DbMap {
	return c.MustGet("project_db").(*gorp.DbMap)
}

func getCurrentProjectConfig(c *gin.Context) *model.ProjectMiscConfig {
	return c.MustGet("project_config").(*model.ProjectMiscConfig)
}

func getDatabaseProfile(dbID proto.DatabaseID) (profile *types.SQLChainProfile, err error) {
	req := &types.QuerySQLChainProfileReq{
		DBID: dbID,
	}
	resp := &types.QuerySQLChainProfileResp{}

	err = mux.RequestBP(route.MCCQuerySQLChainProfile.String(), req, resp)
	if err != nil {
		err = fmt.Errorf("query chain profile failed: %w", err)
		return
	}

	profile = &resp.Profile

	return
}

func getDatabaseLeaderNodeID(dbID proto.DatabaseID) (nodeID proto.NodeID, err error) {
	profile, err := getDatabaseProfile(dbID)
	if err != nil {
		return
	}

	if len(profile.Miners) == 0 {
		err = errors.New("not enough miners")
		return
	}

	nodeID = profile.Miners[0].NodeID

	return
}

func formatUnixTime(t int64) interface{} {
	if t == 0 {
		return nil
	}
	return time.Unix(t, 0).UTC().String()
}
