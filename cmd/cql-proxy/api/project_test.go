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

package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/storage"
	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/crypto/kms"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/route"
	"github.com/CovenantSQL/CovenantSQL/rpc/mux"
	"github.com/CovenantSQL/CovenantSQL/types"
)

// emptyProjectID is a project without any config.
var emptyProjectID = strings.Repeat("1", 64)

// droppedTableNode is the block producer and the miner of emptyProjectID and
// another project. For the other one, it answers a query with the config of a
// dropped table "t" with a column "a", and refuses to read any other type of
// config.
type droppedTableNode struct{}

func (droppedTableNode) QuerySQLChainProfile(
	_ *types.QuerySQLChainProfileReq, resp *types.QuerySQLChainProfileResp) error {
	resp.Profile.Miners = []*types.MinerInfo{{NodeID: conf.GConf.ThisNodeID}}
	return nil
}

func (droppedTableNode) Query(req *types.Request, resp *types.Response) error {
	if string(req.Header.DatabaseID) == emptyProjectID {
		return nil
	}
	if args := req.Payload.Queries[0].Args; len(args) > 0 && args[0].Value != int64(model.ProjectConfigTable) {
		return errors.New("refused")
	}
	resp.Payload = types.ResponsePayload{
		Columns:   []string{"type", "key", "value"},
		DeclTypes: []string{"INTEGER", "TEXT", "BLOB"},
		Rows: []types.ResponseRow{{
			Values: []interface{}{int64(model.ProjectConfigTable), "t", []byte(`{"columns": ["a"], "is_deleted": true}`)},
		}},
	}
	return nil
}

// startNode runs node as the block producer and the miner of all projects.
func startNode(t *testing.T, node interface{}) (err error) {
	conf.GConf, err = conf.LoadConfig("../../../test/node_standalone/config.yaml")
	if err != nil {
		return
	}
	server, err := mux.NewServerWithService(mux.ServiceMap{
		route.BlockProducerRPCName: node,
		route.DBRPCName:            node,
	})
	if err != nil {
		return
	}
	if err = server.InitRPCServer("127.0.0.1:0", conf.GConf.PrivateKeyFile, nil); err != nil {
		return
	}
	go server.Serve()
	conf.GConf.KnownNodes[0].Addr = server.Listener.Addr().String()
	route.InitKMS(filepath.Join(t.TempDir(), "public.keystore"))
	mux.SetCurrentBP(conf.GConf.ThisNodeID)
	t.Cleanup(func() {
		kms.ClosePublicKeyStore()
		server.Stop()
		// the server of another test has the same node ID
		_ = mux.GetSessionPoolInstance().Close()
	})
	return
}

func TestRejectedProjectRequests(t *testing.T) {
	noError := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	noError(startNode(t, droppedTableNode{}))

	db, err := storage.NewDatabase(&config.StorageConfig{
		UseLocalDatabase: true,
		DatabaseID:       filepath.Join(t.TempDir(), "proxy.db"),
	})
	noError(err)
	defer db.Db.Close()
	model.AddTables(db)
	noError(db.CreateTablesIfNotExists())
	account, err := model.AddNewPrivateKey(db, 1)
	noError(err)
	projectID := strings.Repeat("0", 64)
	for _, id := range []string{projectID, emptyProjectID} {
		_, err = model.AddProject(db, proto.DatabaseID(id), 1, account.ID)
		noError(err)
	}

	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("db", db)
		c.Set("session", &model.Session{Store: gin.H{"developer_id": 1}})
	})
	e.PUT("/:db/oauth/:provider", updateProjectOAuthConfig)
	e.PUT("/:db/config/misc", updateProjectMiscConfig)
	e.PATCH("/:db/table/:table", addFieldsToProjectTable)
	e.DELETE("/:db/table/:table", dropProjectTable)
	e.PUT("/:db/table/:table/rules", updateProjectTableRules)
	do := func(projectID, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/"+projectID+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}

	for _, r := range []struct {
		method, path, body string
		status             int
		err                error
	}{
		{"PUT", "/oauth/github", "{}", http.StatusBadRequest, ErrIncompleteOAuthConfig},
		{"PUT", "/oauth/github", `{"client_id": "id"}`, http.StatusInternalServerError, ErrGetProjectConfigFailed},
		{"PUT", "/config/misc", `{"alias": "new"}`, http.StatusInternalServerError, ErrGetProjectConfigFailed},
		{"PATCH", "/table/t", `{"name": "A", "type": "TEXT"}`, http.StatusBadRequest, ErrColumnAlreadyExists},
		{"DELETE", "/table/t", "{}", http.StatusNotFound, ErrTableNotExists},
	} {
		Convey(r.method+" "+r.path, t, func() {
			w := do(projectID, r.method, r.path, r.body)
			So(w.Code, ShouldEqual, r.status)
			So(w.Body.String(), ShouldContainSubstring, r.err.Error())
		})
	}

	Convey("A request that fails before its first write keeps the alias", t, func() {
		p, err := model.GetProjectByID(db, proto.DatabaseID(projectID), 1)
		So(err, ShouldBeNil)
		So(p.Alias, ShouldEqual, projectID[:8])
	})

	Convey("An unknown table takes no rules", t, func() {
		w := do(emptyProjectID, "PUT", "/table/t/rules", `{"rules": {}}`)
		So(w.Code, ShouldEqual, http.StatusInternalServerError)
		So(w.Body.String(), ShouldContainSubstring, ErrTableNotExists.Error())
	})

	Convey("The first OAuth config must be complete", t, func() {
		w := do(emptyProjectID, "PUT", "/oauth/github", `{"client_id": "id"}`)
		So(w.Code, ShouldEqual, http.StatusBadRequest)
		So(w.Body.String(), ShouldContainSubstring, ErrIncompleteOAuthConfig.Error())
	})

	Convey("The first misc config is created", t, func() {
		w := do(emptyProjectID, "PUT", "/config/misc", `{"enabled": true}`)
		So(w.Code, ShouldEqual, http.StatusOK)
	})
}
