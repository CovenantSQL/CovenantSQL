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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-gorp/gorp/v3"
	. "github.com/smartystreets/goconvey/convey"
	"golang.org/x/oauth2"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
)

// providerUser answers the requests of a GitHub login.
type providerUser struct{ user, emails string }

func (g providerUser) RoundTrip(r *http.Request) (*http.Response, error) {
	const token = `{"access_token": "token", "token_type": "bearer"}`
	body := map[string]string{
		"github.com/login/oauth/access_token": token,
		"api.github.com/user":                 g.user,
		"api.github.com/user/emails":          g.emails,
	}[r.URL.Host+r.URL.Path]
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// queryLog collects queries with their arguments.
type queryLog struct{ strings.Builder }

func (l *queryLog) Printf(format string, v ...interface{}) { _, _ = fmt.Fprintf(l, format+"\n", v...) }

func (l *queryLog) contains(part string) bool { return strings.Contains(l.String(), part) }

func TestUserSessions(t *testing.T) {
	p := newTestProject(t)
	enabled := true
	if _, err := model.AddProjectConfig(p.db, model.ProjectConfigOAuth, "github",
		&model.ProjectOAuthConfig{ClientID: "id", ClientSecret: "secret", Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("db", p.proxyDB)
		c.Set("project", p.Project)
		c.Set("config", &config.Config{AdminAuth: &config.AdminAuthConfig{OAuthExpires: time.Hour}})
	})
	admin := e.Group("/admin/:db", adminSessionInject, adminCheck)
	admin.POST("/table", createProjectTable)
	admin.PUT("/table/:table/rules", updateProjectTableRules)
	user := e.Group("/", userSessionInject)
	user.GET("/authorize/:provider", userOAuthAuthorize)
	user.POST("/callback/:provider", userOAuthAPICallback)
	user.GET("/userinfo", userCheckRequireLogin, getUserInfo)
	user.POST("/logout", userCheckRequireLogin, userAuthLogout)
	user.POST("/data/:table/count", userDataCount)

	do := func(method, path, token, body string) string {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CQL-Token", token)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Body.String()
	}
	login := func(provider string, g providerUser) (token string, status int, body string) {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", "/authorize/"+provider, nil))
		location, err := url.Parse(w.Header().Get("Location"))
		So(err, ShouldBeNil)

		ctx, cancel := context.WithTimeout(context.WithValue(
			context.Background(), oauth2.HTTPClient, &http.Client{Transport: g}), 10*time.Second)
		defer cancel()
		req := httptest.NewRequest("POST", "/callback/"+provider+"?code=code&state="+
			url.QueryEscape(location.Query().Get("state")), nil).WithContext(ctx)
		for _, cookie := range w.Result().Cookies() {
			req.AddCookie(cookie)
		}
		w = httptest.NewRecorder()
		e.ServeHTTP(w, req)
		var resp struct{ Data struct{ Token string } }
		So(json.Unmarshal(w.Body.Bytes(), &resp), ShouldBeNil)
		return resp.Data.Token, w.Code, w.Body.String()
	}
	mustLogin := func(name string, id int) (token string) {
		token, status, _ := login("github", providerUser{
			user:   fmt.Sprintf(`{"id": %d, "name": "%s"}`, id, name),
			emails: `[{"email": "` + name + `@example.com", "primary": true, "verified": true}]`,
		})
		So(status, ShouldEqual, http.StatusOK)
		So(token, ShouldNotBeEmpty)
		return
	}
	developer := func(id int64) string {
		token, err := model.NewSession(p.proxyDB, 3600, gin.H{"admin": true, "developer_id": id})
		So(err, ShouldBeNil)
		return token
	}
	path := "/admin/" + string(p.DB)
	createTable := func(table, names, types string) {
		So(do("POST", path+"/table", developer(1), fmt.Sprintf(
			`{"table": "%s", "names": [%s], "types": [%s]}`, table, names, types)), ShouldContainSubstring, `"success":true`)
	}
	// each user has as many notes as their ID, and nobody has one more
	const count = "/data/notes/count"
	notes := func(n int) string { return answer(fmt.Sprintf(`{"count":%d}`, n)) }
	denied := failure(ErrEnforceRuleOnQueryFailed)
	Convey("The project has users", t, func() {
		createTable("notes", `"uid"`, `"NUMBER"`)
		So(do("PUT", path+"/table/notes/rules", developer(1),
			`{"rules": {"count": {"s:logged_in": {"uid": "$user_id"}, "default": null}}}`), ShouldContainSubstring, `"success":true`)
		_, err := p.node.db.Exec(`INSERT INTO "notes" VALUES (1), (2), (2), (NULL)`)
		So(err, ShouldBeNil)
		mustLogin("alice", 11)
		mustLogin("bob", 12)
	})

	Convey("A login gives access to the rows of its user", t, func() {
		alice, bob := mustLogin("alice", 11), mustLogin("bob", 12)
		So(do("POST", count, alice, `{}`), ShouldEqual, notes(1))
		So(do("POST", count, bob, `{}`), ShouldEqual, notes(2))
		So(do("POST", count, "unknown", `{}`), ShouldEqual, denied)
		So(do("POST", count, "", `{}`), ShouldEqual, denied)
		So(do("POST", count+"?token="+bob, "", `{}`), ShouldEqual, notes(2))
		So(do("GET", "/userinfo", alice, ""), ShouldContainSubstring, `"name":"alice"`)
		So(do("GET", "/userinfo", "unknown", ""), ShouldEqual, failure(ErrNotAuthorizedUser))
	})

	Convey("A request does not write to the project", t, func() {
		alice := mustLogin("alice", 11)
		var writes []string
		p.onAnswer(func(query string, _ []interface{}) error {
			if !strings.HasPrefix(strings.ToUpper(query), "SELECT") {
				writes = append(writes, query)
			}
			return nil
		})
		So(do("POST", count, alice, `{}`), ShouldEqual, notes(1))
		So(writes, ShouldBeEmpty)
	})

	Convey("A table that the developer creates holds no sessions", t, func() {
		createTable("session", `"id", "store", "created", "expire"`, `"TEXT", "BINARY", "NUMBER", "NUMBER"`)
		for _, id := range []string{"row", fmt.Sprintf("%x", sha256.Sum256([]byte("row")))} {
			_, err := p.node.db.Exec(`INSERT INTO "session" VALUES (?, ?, 0, ?)`,
				id, []byte(`{"user": true, "user_id": 1, "developer_id": 1}`), time.Now().Unix()+3600)
			So(err, ShouldBeNil)
		}
		So(do("POST", count, "row", `{}`), ShouldEqual, denied)
	})

	Convey("A logout ends the session", t, func() {
		alice, other := mustLogin("alice", 11), mustLogin("alice", 11)
		So(do("POST", "/logout", alice, ""), ShouldEqual, answer("null"))
		So(do("POST", count, alice, `{}`), ShouldEqual, denied)
		So(do("POST", "/logout", alice, ""), ShouldEqual, failure(ErrNotAuthorizedUser))
		So(do("POST", count, other, `{}`), ShouldEqual, notes(1))
	})

	Convey("An expired session is no login and is removed later", t, func() {
		alice := mustLogin("alice", 11)
		_, err := p.node.db.Exec(`UPDATE "____session" SET "expire" = ?`, time.Now().Unix())
		So(err, ShouldBeNil)
		So(do("POST", count, alice, `{}`), ShouldEqual, denied)
		bob := mustLogin("bob", 12)
		var sessions int
		So(p.node.db.QueryRow(`SELECT COUNT(1) FROM "____session"`).Scan(&sessions), ShouldBeNil)
		So(sessions, ShouldEqual, 1)
		So(do("POST", count, bob, `{}`), ShouldEqual, notes(2))
	})

	Convey("No query contains a token", t, func() {
		var queries queryLog
		p.onAnswer(func(query string, args []interface{}) error {
			queries.Printf("%s %q", query, args)
			return nil
		})
		p.proxyDB.TraceOn("", &queries)
		Reset(p.proxyDB.TraceOff)

		alice, admin := mustLogin("alice", 11), developer(1)
		So(do("POST", count, alice, `{}`), ShouldEqual, notes(1))
		So(do("POST", count, admin, `{}`), ShouldEqual, notes(4))
		So(do("POST", "/logout", alice, ""), ShouldEqual, answer("null"))

		for _, part := range []string{
			`insert into "____session"`, `SELECT * FROM "____session"`, `delete from "____session"`,
			`insert into "session"`, `SELECT * FROM "session"`,
		} {
			So(queries.contains(part), ShouldBeTrue)
		}
		So(queries.contains(alice), ShouldBeFalse)
		So(queries.contains(admin), ShouldBeFalse)
	})

	Convey("What is stored of a session is not a token", t, func() {
		mustLogin("alice", 11)
		developer(1)
		for _, db := range []*gorp.DbMap{p.db, p.proxyDB} {
			table, err := db.TableFor(reflect.TypeOf(model.Session{}), false)
			So(err, ShouldBeNil)
			var ids []string
			_, err = db.Select(&ids, `SELECT "id" FROM "`+table.TableName+`"`)
			So(err, ShouldBeNil)
			So(ids, ShouldNotBeEmpty)
			for _, id := range ids {
				So(do("POST", count, id, `{}`), ShouldEqual, denied)
			}
		}
	})

	Convey("The developer of the project sees every row, another one none", t, func() {
		So(do("POST", count, developer(1), `{}`), ShouldEqual, notes(4))
		So(do("POST", count, developer(2), `{}`), ShouldEqual, denied)
		So(do("POST", "/logout", developer(1), ""), ShouldEqual, failure(ErrNotAuthorizedUser))
	})

	refuse := func(prefix string) {
		p.onAnswer(func(query string, _ []interface{}) error {
			if strings.HasPrefix(query, prefix) {
				return errors.New("refused")
			}
			return nil
		})
	}

	Convey("A session that can not be read is not a missing one", t, func() {
		alice := mustLogin("alice", 11)
		refuse(`SELECT * FROM "____session"`)
		So(do("POST", count, alice, `{}`), ShouldEqual, failure(ErrGetSessionFailed))
	})
}
