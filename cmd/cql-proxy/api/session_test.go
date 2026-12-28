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
	"net/http/cookiejar"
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

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/auth"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
)

// providerUser answers the requests of a login at a provider that has the callback in its
// authorization.
type providerUser struct{ user, emails, callback string }

func (g providerUser) RoundTrip(r *http.Request) (*http.Response, error) {
	const token = `{"access_token": "token", "token_type": "bearer"}`
	status := http.StatusOK
	if r.Method == http.MethodPost {
		want := url.Values{
			"grant_type": {"authorization_code"}, "code": {"code"}, "client_id": {"id"}, "client_secret": {"secret"},
		}
		if g.callback != "" {
			want.Set("redirect_uri", g.callback)
		}
		if err := r.ParseForm(); err != nil || !reflect.DeepEqual(r.PostForm, want) {
			r.URL.Path = "refused"
		}
	}
	body, ok := map[string]string{
		"github.com/login/oauth/access_token":        token,
		"api.github.com/user":                        g.user,
		"api.github.com/user/emails":                 g.emails,
		"graph.facebook.com/v3.2/oauth/access_token": token,
		"graph.facebook.com/me":                      g.user,
		"oauth2.googleapis.com/token":                token,
		"www.googleapis.com/oauth2/v2/userinfo":      g.user,
	}[r.URL.Host+r.URL.Path]
	if !ok || body == "" {
		status, body = http.StatusBadRequest, `{"error": {"message": "refused"}}`
	}
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}, nil
}

// queryLog collects queries with their arguments.
type queryLog struct{ strings.Builder }

func (l *queryLog) Printf(format string, v ...interface{}) { _, _ = fmt.Fprintf(l, format+"\n", v...) }

func (l *queryLog) contains(part string) bool { return strings.Contains(l.String(), part) }

func TestUserAPI(t *testing.T) {
	p := newTestProject(t)
	enabled := true
	for _, provider := range []string{"github", "facebook", "google"} {
		if _, err := model.AddProjectConfig(p.db, model.ProjectConfigOAuth, provider,
			&model.ProjectOAuthConfig{ClientID: "id", ClientSecret: "secret", Enabled: &enabled}); err != nil {
			t.Fatal(err)
		}
	}

	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("db", p.proxyDB)
		c.Set("config", &config.Config{
			Hosts:     []string{"proxy.example.com"},
			AdminAuth: &config.AdminAuthConfig{OAuthExpires: time.Hour},
			UserAuth:  &config.UserAuthConfig{Providers: []string{"github", "facebook", "google", "weibo", "other"}},
		})
	})
	AddRoutes(e)

	host := p.Alias + ".proxy.example.com"
	send := func(req *http.Request, token string) *httptest.ResponseRecorder {
		req.Host = host
		if req.ContentLength > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-CQL-Token", token)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}
	do := func(method, path, token, body string) string {
		return send(httptest.NewRequest(method, path, strings.NewReader(body)), token).Body.String()
	}
	// authorize begins a login in a browser with these cookies and returns the state of it
	site := &url.URL{Scheme: "http", Host: host}
	authorize := func(cookies http.CookieJar, provider, callback string) string {
		req := httptest.NewRequest("GET", "/v3/auth/authorize/"+provider+"?callback="+url.QueryEscape(callback), nil)
		for _, cookie := range cookies.Cookies(site) {
			req.AddCookie(cookie)
		}
		w := send(req, "")
		cookies.SetCookies(site, w.Result().Cookies())
		location, err := url.Parse(w.Header().Get("Location"))
		So(err, ShouldBeNil)
		So(location.Query().Get("redirect_uri"), ShouldEqual, callback)
		return location.Query().Get("state")
	}
	// comeBack ends a login after the provider has sent the browser back
	comeBack := func(cookies http.CookieJar, provider, state string, g providerUser) (token string, status int, body string) {
		ctx, cancel := context.WithTimeout(context.WithValue(
			context.Background(), oauth2.HTTPClient, &http.Client{Transport: g}), 10*time.Second)
		defer cancel()
		req := httptest.NewRequest("POST", "/v3/auth/callback/"+provider+"?code=code&state="+
			url.QueryEscape(state), nil).WithContext(ctx)
		for _, cookie := range cookies.Cookies(site) {
			req.AddCookie(cookie)
		}
		w := send(req, "")
		var resp struct{ Data struct{ Token string } }
		So(json.Unmarshal(w.Body.Bytes(), &resp), ShouldBeNil)
		return resp.Data.Token, w.Code, w.Body.String()
	}
	login := func(provider string, g providerUser) (token string, status int, body string) {
		cookies, _ := cookiejar.New(nil)
		return comeBack(cookies, provider, authorize(cookies, provider, g.callback), g)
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
	path := "/v3/admin/project/" + string(p.DB)
	createTable := func(table, names, types string) {
		So(do("POST", path+"/table", developer(1), fmt.Sprintf(
			`{"table": "%s", "names": [%s], "types": [%s]}`, table, names, types)), ShouldContainSubstring, `"success":true`)
	}
	// each user has as many notes as their ID, and nobody has one more
	const count = "/v3/data/notes/count"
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
		So(do("GET", "/v3/userinfo", alice, ""), ShouldContainSubstring, `"name":"alice"`)
		So(do("GET", "/v3/userinfo", "unknown", ""), ShouldEqual, failure(ErrNotAuthorizedUser))

		alias := host
		host = "example.com"
		defer func() { host = alias }()
		So(do("POST", count+"?project="+string(p.DB), alice, `{}`), ShouldEqual, notes(1))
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
		So(do("POST", "/v3/auth/logout", alice, ""), ShouldEqual, answer("null"))
		So(do("POST", count, alice, `{}`), ShouldEqual, denied)
		So(do("POST", "/v3/auth/logout", alice, ""), ShouldEqual, failure(ErrNotAuthorizedUser))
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
		So(do("POST", "/v3/auth/logout", alice, ""), ShouldEqual, answer("null"))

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
		So(do("POST", "/v3/auth/logout", developer(1), ""), ShouldEqual, failure(ErrNotAuthorizedUser))
	})

	refuse := func(prefix string) {
		p.onAnswer(func(query string, _ []interface{}) error {
			if strings.HasPrefix(query, prefix) {
				return errors.New("refused")
			}
			return nil
		})
	}

	userRequests := [][2]string{
		{"GET", "/v3/auth/authorize/github"}, {"GET", "/auth/authorize/github"},
		{"GET", "/v3/auth/callback/github"}, {"GET", "/auth/callback/github"},
		{"POST", "/v3/auth/callback/github"}, {"POST", "/auth/callback/github"},
		{"POST", "/v3/auth/logout"}, {"POST", "/auth/logout"}, {"GET", "/v3/userinfo"},
		{"GET", "/v3/data/open/find"}, {"POST", "/v3/data/open/find"},
		{"GET", "/v3/data/open/count"}, {"POST", "/v3/data/open/count"},
		{"POST", "/v3/data/open/insert"}, {"POST", "/v3/data/open/update"}, {"POST", "/v3/data/open/remove"},
	}
	// refused expects that all requests of a user are answered with an error
	refused := func(token string, status int, err error) {
		for _, r := range userRequests {
			w := send(httptest.NewRequest(r[0], r[1], strings.NewReader(`{}`)), token)
			So(w.Body.String(), ShouldEqual, failure(err))
			So(w.Code, ShouldEqual, status)
		}
	}

	moveConfig := func(from, to model.ProjectConfigType) (err error) {
		_, err = p.node.db.Exec(`UPDATE "____config" SET "type" = ? WHERE "type" = ?`, to, from)
		return
	}

	Convey("A table without rules is open to everyone in an enabled project only", t, func() {
		createTable("open", `"a"`, `"TEXT"`)
		alice := mustLogin("alice", 11)
		for _, token := range []string{"", alice} {
			So(do("POST", "/v3/data/open/insert", token, `{"data": {"a": "x"}}`), ShouldEqual,
				answer(`{"affected_rows":1,"last_insert_id":1}`))
			So(do("POST", "/v3/data/open/update", token, `{"update": {"a": "y"}}`), ShouldEqual,
				answer(`{"affected_rows":1}`))
			So(do("GET", "/v3/data/open/find", token, ""), ShouldEqual, answer(`[{"a":"y"}]`))
			So(do("GET", "/v3/data/open/count", token, ""), ShouldEqual, answer(`{"count":1}`))
			So(do("POST", "/v3/data/open/remove", token, `{}`), ShouldEqual, answer(`{"affected_rows":1}`))
		}

		So(do("PUT", path+"/config/misc", developer(1), `{"enabled": false}`), ShouldContainSubstring, `"success":true`)
		refused("", http.StatusForbidden, ErrProjectIsDisabled)
		refused(alice, http.StatusForbidden, ErrProjectIsDisabled)
		refused(developer(2), http.StatusForbidden, ErrProjectIsDisabled)
		So(do("POST", count, developer(1), `{}`), ShouldEqual, notes(4))

		// a new project has no config
		So(moveConfig(model.ProjectConfigMisc, -1), ShouldBeNil)
		refused("", http.StatusForbidden, ErrProjectIsDisabled)
		So(do("POST", count, developer(1), `{}`), ShouldEqual, notes(4))
		So(moveConfig(-1, model.ProjectConfigMisc), ShouldBeNil)

		So(do("PUT", path+"/config/misc", developer(1), `{"enabled": true}`), ShouldContainSubstring, `"success":true`)
		So(do("POST", count, alice, `{}`), ShouldEqual, notes(1))
	})

	Convey("The rules of a project that was disabled after the check do not count", t, func() {
		p.onAnswer(func(query string, _ []interface{}) error {
			if query == `SELECT * FROM "____config" WHERE "type" = ? LIMIT 1` {
				return moveConfig(model.ProjectConfigMisc, -1)
			}
			return nil
		})
		for _, r := range userRequests[9:] {
			So(do(r[0], r[1], "", `{}`), ShouldEqual, failure(ErrPrepareExecutionContextFailed))
			So(moveConfig(-1, model.ProjectConfigMisc), ShouldBeNil)
		}
		So(do("POST", count, developer(1), `{}`), ShouldEqual, notes(4))
		So(moveConfig(-1, model.ProjectConfigMisc), ShouldBeNil)
	})

	Convey("A project that can not be opened is an error of its own", t, func() {
		moveKey := func(from, to int64) {
			_, err := p.proxyDB.Exec(`UPDATE "private_keys" SET "developer_id" = ? WHERE "developer_id" = ?`, to, from)
			So(err, ShouldBeNil)
		}
		moveKey(1, -1)
		refused("", http.StatusInternalServerError, ErrLoadProjectDatabaseFailed)
		moveKey(-1, 1)
	})

	Convey("A config that can not be read is an error of its own", t, func() {
		alice := mustLogin("alice", 11)
		refuse(`SELECT * FROM "____config" WHERE "type" = ? LIMIT 1`)
		refused(alice, http.StatusInternalServerError, ErrGetProjectConfigFailed)

		refuse(`SELECT * FROM "____config" WHERE "type" = ? AND "key" = ? LIMIT 1`)
		for _, r := range userRequests[:6] {
			So(do(r[0], r[1], "", `{}`), ShouldEqual, failure(ErrGetProjectConfigFailed))
		}
	})

	Convey("A provider that is not enabled is refused", t, func() {
		// the developer has not enabled the first, and the proxy does not allow the second
		for provider, body := range map[string]string{
			"weibo":    `{"client_id": "id", "client_secret": "secret"}`,
			"unlisted": `{"client_id": "id", "client_secret": "secret", "enabled": true}`,
		} {
			So(do("PUT", path+"/oauth/"+provider, developer(1), body), ShouldContainSubstring, `"success":true`)
		}
		for _, r := range userRequests[:6] {
			for _, provider := range []string{"weibo", "unlisted", "unknown"} {
				w := send(httptest.NewRequest(r[0], strings.Replace(r[1], "github", provider, 1), nil), "")
				So(w.Body.String(), ShouldEqual, failure(errors.New("oauth provider disabled")))
				So(w.Code, ShouldEqual, http.StatusForbidden)
			}
		}
	})

	Convey("A provider that is not supported is refused", t, func() {
		_, err := model.AddProjectConfig(p.db, model.ProjectConfigOAuth, "other",
			&model.ProjectOAuthConfig{ClientID: "id", ClientSecret: "secret", Enabled: &enabled})
		So(err, ShouldBeNil)
		for _, r := range userRequests[:6] {
			So(do(r[0], strings.Replace(r[1], "github", "other", 1), "", ""), ShouldEqual,
				failure(auth.ErrUnsupportedUserAuthProvider))
		}
	})

	Convey("A session that can not be read is not a missing one", t, func() {
		alice := mustLogin("alice", 11)
		refuse(`SELECT * FROM "____session"`)
		So(do("POST", count, alice, `{}`), ShouldEqual, failure(ErrGetSessionFailed))
		// and not a disabled project either
		So(moveConfig(model.ProjectConfigMisc, -1), ShouldBeNil)
		So(do("POST", count, alice, `{}`), ShouldEqual, failure(ErrGetSessionFailed))
		So(moveConfig(-1, model.ProjectConfigMisc), ShouldBeNil)
	})

	Convey("A session has the age that is configured", t, func() {
		setAge := func(age time.Duration) string {
			return do("PUT", path+"/config/misc", developer(1), fmt.Sprintf(`{"session_age": %d}`, age))
		}
		So(setAge(time.Minute), ShouldContainSubstring, `"success":true`)
		for _, age := range []time.Duration{time.Second - 1, -time.Minute} {
			So(setAge(age), ShouldContainSubstring, `"success":false`)
		}
		mustLogin("alice", 11)
		var age int
		So(p.node.db.QueryRow(`SELECT MIN("expire" - "created") FROM "____session"`).Scan(&age), ShouldBeNil)
		So(age, ShouldEqual, 60)
	})

	Convey("A login asks the provider for what it reads", t, func() {
		for provider, scope := range map[string]string{
			"google": "openid profile email", "facebook": "email", "github": "user:email read:user",
		} {
			w := send(httptest.NewRequest("GET", "/v3/auth/authorize/"+provider, nil), "")
			location, err := url.Parse(w.Header().Get("Location"))
			So(err, ShouldBeNil)
			So(location.Query().Get("scope"), ShouldEqual, scope)
		}
	})

	Convey("Users without an email are told apart", t, func() {
		tokens := map[string]bool{}
		for i, name := range []string{"carol", "dave", "carol"} {
			token, status, _ := login("facebook", providerUser{
				user: fmt.Sprintf(`{"id": "%d", "name": "%s"}`, i%2+21, name)})
			So(status, ShouldEqual, http.StatusOK)
			So(do("GET", "/v3/userinfo", token, ""), ShouldContainSubstring, `"name":"`+name+`"`)
			tokens[token] = true
		}
		So(tokens, ShouldHaveLength, 3)
		var users int
		So(p.node.db.QueryRow(`SELECT COUNT(1) FROM "____user" WHERE "provider" = 'facebook'`).Scan(&users), ShouldBeNil)
		So(users, ShouldEqual, 2)
	})

	Convey("The provider gets the callback of the authorization with the code", t, func() {
		for provider, g := range map[string]providerUser{
			"github": {
				user:   `{"id": 15, "name": "erin"}`,
				emails: `[{"email": "erin@example.com", "primary": true, "verified": true}]`,
			},
			"facebook": {user: `{"id": "15", "name": "erin", "email": "erin@example.com"}`},
			"google":   {user: `{"id": "15", "name": "erin", "email": "erin@example.com"}`},
		} {
			for _, g.callback = range []string{
				"", "http://" + host + "/auth/callback/" + provider, "https://example.com/login?next=a%20b&x=;",
			} {
				_, status, _ := login(provider, g)
				So(status, ShouldEqual, http.StatusOK)
			}
		}

		// two logins in one browser, the first one ends last
		cookies, _ := cookiejar.New(nil)
		const erin = `{"id": "15", "name": "erin", "email": "erin@example.com"}`
		google := providerUser{user: erin, callback: "https://example.com/a"}
		facebook := providerUser{user: erin, callback: "https://example.com/b"}
		first := authorize(cookies, "google", google.callback)
		second := authorize(cookies, "facebook", facebook.callback)
		_, status, _ := comeBack(cookies, "facebook", second, facebook)
		So(status, ShouldEqual, http.StatusOK)
		_, status, _ = comeBack(cookies, "google", first, google)
		So(status, ShouldEqual, http.StatusOK)
	})

	Convey("A user without an email finds their own rows by $user_email", t, func() {
		createTable("mails", `"email"`, `"TEXT"`)
		So(do("PUT", path+"/table/mails/rules", developer(1), `{"rules": {
			"insert": {"default": {"email": "$user_email"}}, "count": {"default": {"email": "$user_email"}}}}`),
			ShouldContainSubstring, `"success":true`)
		loginAs := func(user string) string {
			token, status, _ := login("facebook", providerUser{user: user})
			So(status, ShouldEqual, http.StatusOK)
			return token
		}
		const carol, dave = `{"id": "21", "name": "carol"}`, `{"id": "22", "name": "dave"}`
		So(do("POST", "/v3/data/mails/insert", loginAs(carol), `{"data": {"email": ""}}`), ShouldEqual,
			answer(`{"affected_rows":1,"last_insert_id":1}`))
		So(do("GET", "/v3/data/mails/count", loginAs(carol), ""), ShouldEqual, answer(`{"count":1}`))
		So(do("GET", "/v3/data/mails/count", loginAs(dave), ""), ShouldEqual, answer(`{"count":0}`))
	})

	Convey("Two users of a provider never have the same email", t, func() {
		token, status, _ := login("github", providerUser{
			user:   `{"id": 13, "name": "eve"}`,
			emails: `[{"email": "alice@example.com", "primary": true, "verified": true}]`,
		})
		So(status, ShouldEqual, http.StatusInternalServerError)
		So(token, ShouldBeEmpty)
		So(do("PUT", path+"/user/2", developer(1), `{"email": "alice@example.com"}`),
			ShouldEqual, failure(ErrUpdateUserConflictWithExisting))
	})

	Convey("A login changes the state only of a user registered in advance", t, func() {
		state := func(name string) (state model.ProjectUserState) {
			So(p.node.db.QueryRow(`SELECT "state" FROM "____user" WHERE "name" = ?`, name).Scan(&state), ShouldBeNil)
			return
		}
		So(do("POST", path+"/user", developer(1), `{"provider": "github", "name": "frank", "email": "frank@example.com"}`),
			ShouldContainSubstring, `"success":true`)
		So(state("frank"), ShouldEqual, model.ProjectUserStatePreRegistered)
		frank := mustLogin("frank", 14)
		So(state("frank"), ShouldEqual, model.ProjectUserStateEnabled)
		So(do("GET", "/v3/userinfo", frank, ""), ShouldContainSubstring, `"provide_id":"14"`)

		p.onAnswer(func(query string, _ []interface{}) error {
			if !strings.HasPrefix(query, `SELECT * FROM "____user" WHERE "provider" = ?`) {
				return nil
			}
			_, err := p.node.db.Exec(`UPDATE "____user" SET "state" = ? WHERE "name" = 'frank'`,
				model.ProjectUserStateDisabled)
			return err
		})
		frank = mustLogin("frank", 14)
		So(state("frank"), ShouldEqual, model.ProjectUserStateDisabled)
		So(do("POST", count, frank, `{}`), ShouldEqual, denied)
	})

	Convey("A user that can not be read is not a new one", t, func() {
		refuse(`SELECT * FROM "____user"`)
		_, status, _ := login("github", providerUser{
			user:   `{"id": 11, "name": "alice"}`,
			emails: `[{"email": "new@example.com", "primary": true, "verified": true}]`,
		})
		So(status, ShouldEqual, http.StatusInternalServerError)
		var users int
		So(p.node.db.QueryRow(`SELECT COUNT(1) FROM "____user" WHERE "email" = 'new@example.com'`).Scan(&users),
			ShouldBeNil)
		So(users, ShouldEqual, 0)
	})

	Convey("A login that the provider does not confirm fails", t, func() {
		for _, g := range []providerUser{
			{user: `null`, emails: `[]`},
			{user: `{"id": 13}`, emails: `null`},
			{user: `{"id": 13}`, emails: `[{"email": "a@example.com", "primary": true, "verified": false}]`},
			{user: `{"id": 13}`, emails: `[{"email": "a@example.com", "primary": false, "verified": true}]`},
		} {
			token, status, body := login("github", g)
			So(token, ShouldBeEmpty)
			So(status, ShouldEqual, http.StatusBadRequest)
			So(body, ShouldContainSubstring, "could not get user")
		}
		token, status, body := login("facebook", providerUser{})
		So(token, ShouldBeEmpty)
		So(status, ShouldEqual, http.StatusBadRequest)
		So(body, ShouldContainSubstring, "could not get user id")
	})
}

func TestAdminPassword(t *testing.T) {
	p := newTestProject(t)
	cfg := &config.AdminAuthConfig{OAuthExpires: time.Hour, AdminPassword: "password"}

	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("db", p.proxyDB)
		c.Set("config", &config.Config{AdminAuth: cfg})
		c.Set("auth", auth.NewAdminAuth(cfg))
	}, adminSessionInject)
	e.GET("/authorize", adminOAuthAuthorize)
	e.POST("/callback", adminOAuthCallback)
	e.GET("/userinfo", adminCheck, getDeveloperInfo)
	e.POST("/logout", adminOAuthLogout)
	do := func(method, path, token string) (status int, body string) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-CQL-Token", token)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	Convey("The password logs in the admin", t, func() {
		var start struct{ Data struct{ State string } }
		_, body := do("GET", "/authorize", "")
		So(json.Unmarshal([]byte(body), &start), ShouldBeNil)
		callback := "/callback?state=" + start.Data.State + "&code="
		status, _ := do("POST", callback+"wrong", "")
		So(status, ShouldEqual, http.StatusForbidden)

		for i := 0; i < 2; i++ {
			status, body := do("POST", callback+"password", "")
			So(status, ShouldEqual, http.StatusOK)
			var resp struct{ Data struct{ Token string } }
			So(json.Unmarshal([]byte(body), &resp), ShouldBeNil)

			_, body = do("GET", "/userinfo", resp.Data.Token)
			So(body, ShouldEqual, answer(`{"email":"","extra":{},"name":"admin"}`))
			_, body = do("POST", "/logout", resp.Data.Token)
			So(body, ShouldEqual, answer("null"))
			_, body = do("GET", "/userinfo", resp.Data.Token)
			So(body, ShouldEqual, failure(ErrNotAuthorizedAdmin))
		}
		developers, err := p.proxyDB.SelectInt(`SELECT COUNT(1) FROM "developer"`)
		So(err, ShouldBeNil)
		So(developers, ShouldEqual, 1)
	})
}
