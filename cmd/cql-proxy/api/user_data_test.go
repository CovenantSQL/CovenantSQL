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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-gorp/gorp/v3"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/storage"
	"github.com/CovenantSQL/CovenantSQL/conf"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
)

// sqliteNode is the block producer and the miner of a project whose database is
// a local SQLite file. It calls answering, if set, with a query it has executed
// before it answers with the result, or with the error of answering.
type sqliteNode struct {
	db        *sql.DB
	answering func(query string, args []interface{}) error
}

func (n *sqliteNode) QuerySQLChainProfile(
	_ *types.QuerySQLChainProfileReq, resp *types.QuerySQLChainProfileResp) error {
	resp.Profile.Miners = []*types.MinerInfo{{NodeID: conf.GConf.ThisNodeID}}
	return nil
}

func (n *sqliteNode) Query(req *types.Request, resp *types.Response) (err error) {
	query := req.Payload.Queries[0]
	args := make([]interface{}, len(query.Args))
	for i, arg := range query.Args {
		args[i] = arg.Value
	}

	if req.Header.QueryType == types.WriteQuery {
		var result sql.Result
		if result, err = n.db.Exec(query.Pattern, args...); err != nil {
			return
		}
		resp.Header.AffectedRows, _ = result.RowsAffected()
		resp.Header.LastInsertID, _ = result.LastInsertId()
	} else if err = n.read(query.Pattern, args, &resp.Payload); err != nil {
		return
	}

	if n.answering != nil {
		err = n.answering(query.Pattern, args)
	}
	return
}

func (n *sqliteNode) read(query string, args []interface{}, payload *types.ResponsePayload) (err error) {
	rows, err := n.db.Query(query, args...)
	if err != nil {
		return
	}
	defer rows.Close()

	if payload.Columns, err = rows.Columns(); err != nil {
		return
	}
	payload.DeclTypes = make([]string, len(payload.Columns))
	for rows.Next() {
		values := make([]interface{}, len(payload.Columns))
		dest := make([]interface{}, len(values))
		for i := range values {
			dest[i] = &values[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return
		}
		payload.Rows = append(payload.Rows, types.ResponseRow{Values: values})
	}
	return rows.Err()
}

func (*sqliteNode) Ack(*types.Ack, *types.AckResponse) error { return nil }

// testProject is a project of developer 1 in the database proxyDB of a proxy.
type testProject struct {
	*model.Project
	proxyDB *gorp.DbMap
	node    *sqliteNode
	db      *gorp.DbMap // the database on node as the proxy opens it
}

func newTestProject(t *testing.T) *testProject {
	noError := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var (
		p   testProject
		err error
	)
	p.node = &sqliteNode{}
	p.node.db, err = sql.Open("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	noError(err)
	t.Cleanup(func() { _ = p.node.db.Close() })
	noError(startNode(t, p.node))

	p.proxyDB, err = storage.NewDatabase(&config.StorageConfig{
		UseLocalDatabase: true,
		DatabaseID:       filepath.Join(t.TempDir(), "proxy.db"),
	})
	noError(err)
	t.Cleanup(func() { _ = p.proxyDB.Db.Close() })
	model.AddTables(p.proxyDB)
	noError(p.proxyDB.CreateTablesIfNotExists())
	account, err := model.AddNewPrivateKey(p.proxyDB, 1)
	noError(err)
	p.Project, err = model.AddProject(p.proxyDB, proto.DatabaseID(strings.Repeat("0", 64)), 1, account.ID)
	noError(err)
	noError(account.LoadPrivateKey())
	p.db, err = initProjectDB(p.DB, account.Key)
	noError(err)
	noError(p.db.CreateTables())
	enabled := true
	_, err = model.AddProjectConfig(
		p.db, model.ProjectConfigMisc, "", &model.ProjectMiscConfig{Enabled: &enabled, EnableSignUp: &enabled})
	noError(err)
	return &p
}

// onAnswer sets the hook of the node until the end of the test case.
func (p *testProject) onAnswer(f func(query string, args []interface{}) error) {
	p.node.answering = f
	Reset(func() { p.node.answering = nil })
}

func answer(data string) string { return fmt.Sprintf(`{"data":%s,"msg":"","success":true}`, data) }

func failure(err error) string { return fmt.Sprintf(`{"msg":"%s","success":false}`, err) }

func TestDataRules(t *testing.T) {
	p := newTestProject(t)
	for _, user := range [][]string{{"alice", "alice@example.com"}, {"bob", "bob@example.com"}, {"", "nameless@example.com"}} {
		_, err := model.EnsureProjectUser(
			p.db, "github", user[0], user[0], user[1], nil, true, model.ProjectUserStateEnabled)
		if err != nil {
			t.Fatal(err)
		}
	}

	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("db", p.proxyDB)
		c.Set("project", p.Project)
	})
	admin := e.Group("/admin/:db", func(c *gin.Context) {
		c.Set("session", &model.Session{Store: gin.H{"developer_id": 1}})
	})
	admin.PUT("/config/misc", updateProjectMiscConfig)
	admin.PUT("/config/group", updateProjectGroupConfig)
	admin.PUT("/oauth/:provider", updateProjectOAuthConfig)
	admin.POST("/table", createProjectTable)
	admin.PATCH("/table/:table", addFieldsToProjectTable)
	admin.DELETE("/table/:table", dropProjectTable)
	admin.PUT("/table/:table/rules", updateProjectTableRules)
	data := e.Group("/data/:table", func(c *gin.Context) {
		s := &model.Session{}
		if user := c.GetHeader("user"); user != "" {
			s.Store = gin.H{"user_id": user}
		}
		c.Set("session", s)
	})
	data.POST("/find", userDataFind)
	data.POST("/count", userDataCount)
	data.POST("/insert", userDataInsert)
	data.POST("/update", userDataUpdate)
	data.POST("/remove", userDataRemove)

	do := func(method, path, user, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("user", user)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}
	configure := func(method, path, body string) int {
		return do(method, "/admin/"+string(p.DB)+path, "", body).Code
	}
	const (
		anonymous = ""
		alice     = "1"
		bob       = "2"
		nameless  = "3"
	)
	query := func(user, path, body string) string {
		return do("POST", "/data/"+path, user, body).Body.String()
	}
	denied := failure(ErrEnforceRuleOnQueryFailed)

	// during runs second as soon as the node has executed the nth query of first, before first gets
	// the answer, and returns the status of both. The second one may have to wait until the first
	// is done.
	during := func(n int, first, second func() int) (int, int) {
		done := make(chan int, 1)
		p.onAnswer(func(string, []interface{}) error {
			if n--; n == 0 {
				p.node.answering = nil
				go func() { done <- second() }()
				select {
				case status := <-done:
					done <- status
				case <-time.After(200 * time.Millisecond):
				}
			}
			return nil
		})
		status := first()
		if n > 0 {
			return status, 0 // first has failed before
		}
		return status, <-done
	}
	createTable := func(table string) {
		So(configure("POST", "/table", `{"table": "`+table+`", "names": ["uid", "a", "b"],
			"types": ["NUMBER", "TEXT", "TEXT"]}`), ShouldEqual, http.StatusOK)
	}

	Convey("A table without rules is open to everyone", t, func() {
		createTable("open")
		for _, rules := range []string{"", `{"rules": {}}`, `{"rules": null}`} {
			if rules != "" {
				So(configure("PUT", "/table/open/rules", rules), ShouldEqual, http.StatusOK)
			}
			for _, user := range []string{anonymous, alice} {
				_, err := p.node.db.Exec(`DELETE FROM "open"`)
				So(err, ShouldBeNil)
				So(query(user, "open/insert", `{"data": {"a": "x"}}`), ShouldEqual,
					answer(`{"affected_rows":1,"last_insert_id":1}`))
				So(query(user, "open/update", `{"update": {"b": "y"}}`), ShouldEqual, answer(`{"affected_rows":1}`))
				So(query(user, "open/find", `{}`), ShouldEqual, answer(`[{"a":"x","b":"y","uid":null}]`))
				So(query(user, "open/count", `{}`), ShouldEqual, answer(`{"count":1}`))
				So(query(user, "open/remove", `{}`), ShouldEqual, answer(`{"affected_rows":1}`))
			}
		}
	})

	Convey("Rules that can not be loaded are not a table without rules", t, func() {
		createTable("unloaded")
		refused := 0
		p.onAnswer(func(query string, _ []interface{}) error {
			// the config of the project itself is read with LIMIT 1
			if strings.Contains(query, `"____config"`) && !strings.Contains(query, "LIMIT 1") {
				refused++
				return errors.New("refused")
			}
			return nil
		})
		body := query(anonymous, "unloaded/count", `{}`)
		p.node.answering = nil
		So(refused, ShouldEqual, 1)
		So(body, ShouldEqual, failure(ErrPrepareExecutionContextFailed))

		_, err := p.node.db.Exec(`UPDATE "____config" SET "value" = '{"columns": ["a"]' WHERE "key" = 'unloaded'`)
		So(err, ShouldBeNil)
		So(query(anonymous, "unloaded/count", `{}`), ShouldEqual, failure(ErrPrepareExecutionContextFailed))
		_, err = p.node.db.Exec(`DELETE FROM "____config" WHERE "key" = 'unloaded'`)
		So(err, ShouldBeNil)
		So(query(anonymous, "unloaded/count", `{}`), ShouldEqual, failure(ErrPrepareExecutionContextFailed))
	})

	Convey("Users see and change their own rows only", t, func() {
		createTable("private")
		own := `{"s:logged_in": {"uid": "$user_id"}}`
		So(configure("PUT", "/table/private/rules", fmt.Sprintf(`{"rules": {
			"find": %[1]s, "count": %[1]s, "insert": %[1]s, "remove": %[1]s,
			"update": {"filter": %[1]s, "update": %[1]s}}}`, own)), ShouldEqual, http.StatusOK)

		for _, r := range []struct{ user, query, body, answer string }{
			{alice, "insert", `{"data": {"a": "x", "uid": 2}}`, answer(`{"affected_rows":1,"last_insert_id":1}`)},
			{bob, "insert", `{"data": {"a": "y"}}`, answer(`{"affected_rows":1,"last_insert_id":2}`)},
			{alice, "update", `{"update": {"b": "z", "uid": 2}}`, answer(`{"affected_rows":1}`)},
			{alice, "find", `{}`, answer(`[{"a":"x","b":"z","uid":1}]`)},
			{bob, "find", `{"filter": {"$or": [{"uid": 1}, {}]}}`, answer(`[{"a":"y","b":null,"uid":2}]`)},
			{bob, "count", `{}`, answer(`{"count":1}`)},
			{bob, "update", `{"update": {"$set": {"a": "x"}, "$inc": {"a": 1}}}`, denied},
			{bob, "remove", `{}`, answer(`{"affected_rows":1}`)},
			{alice, "count", `{}`, answer(`{"count":1}`)},
			{anonymous, "find", `{}`, denied},
			{anonymous, "count", `{}`, denied},
			{anonymous, "insert", `{"data": {"a": "x"}}`, denied},
			{anonymous, "update", `{"update": {"a": "x"}}`, denied},
			{anonymous, "remove", `{}`, denied},
		} {
			So(query(r.user, "private/"+r.query, r.body), ShouldEqual, r.answer)
		}
	})

	Convey("A rule with a variable that the caller lacks denies the query", t, func() {
		createTable("owned")
		_, err := p.node.db.Exec(`INSERT INTO "owned" VALUES (0, '', ''), (1, 'alice', 'alice@example.com')`)
		So(err, ShouldBeNil)
		for variable, column := range map[string]string{"$user_id": "uid", "$user_name": "a", "$user_email": "b"} {
			So(configure("PUT", "/table/owned/rules", fmt.Sprintf(
				`{"rules": {"count": {"default": {"%s": "%s"}}}}`, column, variable)), ShouldEqual, http.StatusOK)
			So(query(alice, "owned/count", `{}`), ShouldEqual, answer(`{"count":1}`))
			So(query(anonymous, "owned/count", `{}`), ShouldEqual, denied)
			if variable == "$user_name" {
				So(query(nameless, "owned/count", `{}`), ShouldEqual, denied)
			}
		}
	})

	Convey("A user who has signed up has the time of it", t, func() {
		createTable("timed")
		_, err := p.node.db.Exec(`INSERT INTO "timed" VALUES (0, '', ''), (1, '', '')`)
		So(err, ShouldBeNil)
		for _, variable := range []string{"$user_created", "$user_last_login"} {
			for operator, count := range map[string]int{"$gte": 0, "$lt": 2} {
				So(configure("PUT", "/table/timed/rules", fmt.Sprintf(
					`{"rules": {"count": {"default": {"uid": {"%s": "%s"}}}}}`, operator, variable)),
					ShouldEqual, http.StatusOK)
				So(query(alice, "timed/count", `{}`), ShouldEqual, answer(fmt.Sprintf(`{"count":%d}`, count)))
			}
		}
	})

	Convey("A table created later follows its rules", t, func() {
		createTable("later")
		So(query(anonymous, "later/count", `{}`), ShouldEqual, answer(`{"count":0}`))
		So(configure("PUT", "/table/later/rules", `{"rules": {"count": {"default": null}}}`),
			ShouldEqual, http.StatusOK)
		So(query(anonymous, "later/count", `{}`), ShouldEqual, denied)
	})

	Convey("A request that has read older rules does not bring them back", t, func() {
		createTable("changed")
		// a change of the groups reads the rules of all tables
		groups, rules := during(1, func() int {
			return configure("PUT", "/config/group", `{"groups": {"staff": [1]}}`)
		}, func() int {
			return configure("PUT", "/table/changed/rules", `{"rules": {"count": {"default": null}}}`)
		})
		So(groups, ShouldEqual, http.StatusOK)
		So(rules, ShouldEqual, http.StatusOK)
		So(query(anonymous, "changed/count", `{}`), ShouldEqual, denied)
	})

	const ok = http.StatusOK
	request := func(method, path, body string) func() int {
		return func() int { return configure(method, path, body) }
	}

	Convey("Two changes of a project at the same time both apply", t, func() {
		const denyCount = `{"rules": {"count": {"default": null}, "find": {"default": {}}}}`
		for n := 1; n <= 3; n++ {
			table := fmt.Sprint("columns", n)
			createTable(table)
			first, second := during(n, request("PATCH", "/table/"+table, `{"name": "c", "type": "TEXT"}`),
				request("PATCH", "/table/"+table, `{"name": "d", "type": "TEXT"}`))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			So(query(anonymous, table+"/find", `{"filter": {"c": "x", "d": "x"}}`), ShouldEqual, answer("null"))

			table = fmt.Sprint("extended", n)
			createTable(table)
			first, second = during(n, request("PATCH", "/table/"+table, `{"name": "c", "type": "TEXT"}`),
				request("PUT", "/table/"+table+"/rules", denyCount))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			So(query(anonymous, table+"/find", `{"filter": {"c": "x"}}`), ShouldEqual, answer("null"))
			So(query(anonymous, table+"/count", `{}`), ShouldEqual, denied)

			table = fmt.Sprint("dropped", n)
			createTable(table)
			first, second = during(n, request("DELETE", "/table/"+table, `{}`),
				request("PUT", "/table/"+table+"/rules", denyCount))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			So(query(anonymous, table+"/find", `{}`), ShouldEqual, failure(ErrPrepareExecutionContextFailed))
		}
		for n := 1; n <= 2; n++ {
			table := fmt.Sprint("ruled", n)
			createTable(table)
			first, second := during(n, request("PUT", "/table/"+table+"/rules", denyCount),
				request("DELETE", "/table/"+table, `{}`))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			// the table is gone, not just denied
			So(query(anonymous, table+"/count", `{}`), ShouldEqual, failure(ErrPrepareExecutionContextFailed))

			So(configure("PUT", "/config/misc", `{"sign_up_verify": false, "alias": "old"}`), ShouldEqual, ok)
			first, second = during(n, request("PUT", "/config/misc", `{"sign_up_verify": true}`),
				request("PUT", "/config/misc", `{"alias": "new"}`))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			_, misc, err := model.GetProjectMiscConfig(p.db)
			So(err, ShouldBeNil)
			So(misc.ShouldVerifyAfterSignUp(), ShouldBeTrue)
			So(misc.Alias, ShouldEqual, "new")

			provider := fmt.Sprint("provider", n)
			So(configure("PUT", "/oauth/"+provider, `{"client_id": "old", "client_secret": "old"}`), ShouldEqual, ok)
			first, second = during(n, request("PUT", "/oauth/"+provider, `{"client_id": "new"}`),
				request("PUT", "/oauth/"+provider, `{"client_secret": "new"}`))
			So([]int{first, second}, ShouldResemble, []int{ok, ok})
			_, oauth, err := model.GetProjectOAuthConfig(p.db, provider)
			So(err, ShouldBeNil)
			So([]string{oauth.ClientID, oauth.ClientSecret}, ShouldResemble, []string{"new", "new"})
		}
	})

	Convey("A group is not removed while a rule refers to it", t, func() {
		for n := 1; n <= 2; n++ {
			for _, removeFirst := range []bool{true, false} {
				table := fmt.Sprintf("staff%d%t", n, removeFirst)
				createTable(table)
				So(configure("PUT", "/config/group", `{"groups": {"staff": [1]}}`), ShouldEqual, ok)
				remove := request("PUT", "/config/group", `{"groups": {}}`)
				refer := request("PUT", "/table/"+table+"/rules",
					`{"rules": {"count": {"g:staff": {}, "default": null}}}`)
				if removeFirst {
					first, second := during(n, remove, refer)
					So([]int{first, second}, ShouldResemble, []int{ok, http.StatusBadRequest})
					So(query(anonymous, table+"/count", `{}`), ShouldEqual, answer(`{"count":0}`))
				} else {
					first, second := during(n, refer, remove)
					So([]int{first, second}, ShouldResemble, []int{ok, http.StatusBadRequest})
					So(query(alice, table+"/count", `{}`), ShouldEqual, answer(`{"count":0}`))
					So(query(anonymous, table+"/count", `{}`), ShouldEqual, denied)
				}
				So(configure("DELETE", "/table/"+table, `{}`), ShouldEqual, ok)
			}
		}
	})

	Convey("Only changes of the same project wait, as long as their client does", t, func() {
		other, err := model.AddProject(p.proxyDB, proto.DatabaseID(strings.Repeat("1", 64)), 1, p.Account)
		So(err, ShouldBeNil)
		createTable("waiting")
		// send returns the status of a request whose client goes after patience
		send := func(patience time.Duration, method string, project proto.DatabaseID, path, body string) int {
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			defer cancel()
			req := httptest.NewRequest(method, "/admin/"+string(project)+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req.WithContext(ctx))
			return w.Code
		}
		var read string
		var change, gone int
		p.onAnswer(func(string, []interface{}) error {
			p.node.answering = nil
			read = query(anonymous, "waiting/count", `{}`)
			change = send(time.Second, "PUT", other.DB, "/config/group", `{"groups": {}}`)
			gone = send(50*time.Millisecond, "DELETE", p.DB, "/table/waiting", `{}`)
			return nil
		})
		So(configure("PATCH", "/table/waiting", `{"name": "c", "type": "TEXT"}`), ShouldEqual, ok)
		So(read, ShouldEqual, answer(`{"count":0}`))
		So(change, ShouldEqual, ok)
		So(gone, ShouldEqual, http.StatusForbidden)
		So(query(anonymous, "waiting/find", `{"filter": {"c": "x"}}`), ShouldEqual, answer("null"))
	})

	Convey("Rules follow their groups", t, func() {
		createTable("grouped")
		So(configure("PUT", "/config/group", `{"groups": {"staff": [1]}}`), ShouldEqual, http.StatusOK)
		So(configure("PUT", "/table/grouped/rules", `{"rules": {"count": {"g:staff": {}, "default": null}}}`),
			ShouldEqual, http.StatusOK)
		So(query(alice, "grouped/count", `{}`), ShouldEqual, answer(`{"count":0}`))
		So(query(bob, "grouped/count", `{}`), ShouldEqual, denied)

		So(configure("PUT", "/config/group", `{"groups": {"staff": [2]}}`), ShouldEqual, http.StatusOK)
		So(query(alice, "grouped/count", `{}`), ShouldEqual, denied)
		So(query(bob, "grouped/count", `{}`), ShouldEqual, answer(`{"count":0}`))

		// a group in use can not be removed, and rules that are refused change nothing
		So(configure("PUT", "/config/group", `{"groups": {}}`), ShouldEqual, http.StatusBadRequest)
		So(configure("PUT", "/table/grouped/rules", `{"rules": {"count": {"g:unknown": {}}}}`),
			ShouldEqual, http.StatusBadRequest)
		So(configure("PUT", "/table/grouped/rules", `{}`), ShouldEqual, http.StatusBadRequest)
		So(query(alice, "grouped/count", `{}`), ShouldEqual, denied)

		So(configure("DELETE", "/table/grouped", `{}`), ShouldEqual, http.StatusOK)
		So(configure("PUT", "/config/group", `{"groups": {}}`), ShouldEqual, http.StatusOK)
	})
}
