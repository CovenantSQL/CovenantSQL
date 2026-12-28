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

package auth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
	"golang.org/x/oauth2"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/config"
)

type roundTripper func(*http.Request) string

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(f(r))),
		Request:    r,
	}, nil
}

func TestAdminGithubLogin(t *testing.T) {
	a := NewAdminAuth(&config.AdminAuthConfig{
		OAuthEnabled: true, GithubAppID: []string{"id"}, GithubAppSecret: []string{"secret"}})
	login := func(user string) (*AdminUserInfo, error) {
		client := &http.Client{Transport: roundTripper(func(r *http.Request) string {
			if r.URL.String() == GithubGetUserURL {
				return user
			}
			return `{"access_token": "github", "token_type": "bearer"}`
		})}
		return a.HandleLogin(context.WithValue(context.Background(), oauth2.HTTPClient, client), "state", "code")
	}

	Convey("Only a GitHub user is an admin", t, func() {
		user, err := login(`{"id": 1, "name": "name"}`)
		So(err, ShouldBeNil)
		So(user.ID, ShouldEqual, 1)

		for _, body := range []string{`null`, `{}`, `[]`, ``} {
			_, err = login(body)
			So(err, ShouldNotBeNil)
		}
	})
}
