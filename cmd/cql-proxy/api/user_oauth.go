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
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-gorp/gorp/v3"

	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/auth"
	"github.com/CovenantSQL/CovenantSQL/cmd/cql-proxy/model"
)

func userOAuthAuthorize(c *gin.Context) {
	r := struct {
		Provider string `json:"provider" form:"provider" uri:"provider" binding:"required"`
		Callback string `json:"callback" form:"callback" binding:"omitempty,url"`
	}{}

	_ = c.ShouldBindUri(&r)

	if err := c.ShouldBind(&r); err != nil {
		abortWithError(c, http.StatusBadRequest, err)
		return
	}

	if oauthConfig := getUserOAuthConfig(c, r.Provider); oauthConfig != nil {
		auth.HandleUserAuth(
			c,
			r.Provider,
			oauthConfig.ClientID,
			oauthConfig.ClientSecret,
			r.Callback,
			func(err error) { abortWithError(c, http.StatusBadRequest, err) },
		)
	}
}

func userOAuthCallback(c *gin.Context) {
	r := struct {
		Provider string `json:"provider" form:"provider" uri:"provider" binding:"required"`
	}{}

	_ = c.ShouldBindUri(&r)

	if err := c.ShouldBind(&r); err != nil {
		abortWithError(c, http.StatusBadRequest, err)
		return
	}

	// TODO(): callback to popup parent page, require cql-dbaas js driver integration
	if oauthConfig := getUserOAuthConfig(c, r.Provider); oauthConfig != nil {
		auth.HandleUserCallback(
			c,
			r.Provider,
			oauthConfig.ClientID,
			oauthConfig.ClientSecret,
			func(user *auth.UserInfo) { loginUser(c, r.Provider, user) },
			func(err error) { abortWithError(c, http.StatusBadRequest, err) },
		)
	}
}

// getUserOAuthConfig returns the config of a provider that the proxy allows and the project enables.
// Without one it answers the request and returns nil.
func getUserOAuthConfig(c *gin.Context, provider string) *model.ProjectOAuthConfig {
	_, oauthConfig, err := model.GetProjectOAuthConfig(getCurrentProjectDB(c), provider)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = c.Error(err)
		abortWithError(c, http.StatusInternalServerError, ErrGetProjectConfigFailed)
		return nil
	}

	if !oauthConfig.IsEnabled() || !slices.Contains(getConfig(c).UserAuth.Providers, provider) {
		abortWithError(c, http.StatusForbidden, errors.New("oauth provider disabled"))
		return nil
	}

	return oauthConfig
}

// loginUser saves the user info and answers with a new session.
func loginUser(c *gin.Context, provider string, user *auth.UserInfo) {
	projectDB, miscConfig := getCurrentProjectDB(c), getCurrentProjectConfig(c)

	newUserState := model.ProjectUserStateEnabled
	if miscConfig.ShouldVerifyAfterSignUp() {
		newUserState = model.ProjectUserStateWaitSignedConfirm
	}

	if user.Email == "" {
		// use dummy email, it is unique for the users of a provider
		user.Email = user.UID + "@fake.email." + provider + ".com"
	}

	u, err := model.EnsureProjectUser(
		projectDB,
		provider,
		user.UID,
		user.Name,
		user.Email,
		user.Extra,
		miscConfig.SupportSignUp(),
		newUserState,
	)
	if err != nil {
		abortWithError(c, http.StatusInternalServerError, fmt.Errorf("user register/login failed: %w", err))
		return
	}

	// use settings from admin oauth
	sessionExpireSeconds := int64(getConfig(c).AdminAuth.OAuthExpires.Seconds())

	if miscConfig.SessionAge > 0 {
		sessionExpireSeconds = int64(miscConfig.SessionAge.Seconds())
	}

	token, err := model.NewSession(projectDB, sessionExpireSeconds, gin.H{
		"user":    true,
		"user_id": u.ID,
	})
	if err != nil {
		abortWithError(c, http.StatusInternalServerError, fmt.Errorf("new user session failed: %w", err))
		return
	}

	responseWithData(c, http.StatusOK, gin.H{
		"token": token,
		"name":  u.Name,
		"email": u.Email,
		"extra": u.Extra,
	})
}

func userCheckRequireLogin(c *gin.Context) {
	s := getSession(c)

	if s.MustGetBool("user") {
		c.Next()
		return
	}

	abortWithError(c, http.StatusForbidden, ErrNotAuthorizedUser)
}

func projectIDInject(c *gin.Context) {
	// load project alias
	cfg := getConfig(c)
	if cfg == nil || len(cfg.Hosts) == 0 {
		abortWithError(c, http.StatusInternalServerError, ErrNoPublicServiceHosts)
		return
	}

	host := c.Request.Host
	var (
		p   *model.Project
		err error
	)

	for _, h := range cfg.Hosts {
		if strings.HasSuffix(host, h) {
			// treat prefix as string
			projectAlias := strings.TrimRight(host[:len(host)-len(h)], ".")
			p, err = model.GetProject(model.GetDB(c), projectAlias)
			if err == nil {
				break
			}
		}
	}

	// try use uri/json/form arguments
	if p == nil {
		r := struct {
			Project string `form:"project" uri:"project" binding:"required,len=64"`
		}{}

		_ = c.ShouldBindUri(&r)

		// should not use ShouldBind, json form bind is not repeatable
		if err = c.ShouldBindQuery(&r); err != nil {
			abortWithError(c, http.StatusBadRequest, err)
			return
		}

		p, err = model.GetProject(model.GetDB(c), r.Project)
	}

	if p != nil {
		c.Set("project", p)
	} else {
		_ = c.Error(err)
		abortWithError(c, http.StatusBadRequest, ErrGetProjectFailed)
		return
	}

	c.Next()
}

func getUserInfo(c *gin.Context) {
	u, err := model.GetProjectUser(getCurrentProjectDB(c), getUserID(c))
	if err != nil {
		_ = c.Error(err)
		abortWithError(c, http.StatusForbidden, ErrGetProjectUserFailed)
		return
	}

	responseWithData(c, http.StatusOK, gin.H{
		"name":       u.Name,
		"email":      u.Email,
		"extra":      u.Extra,
		"provider":   u.Provider,
		"provide_id": u.ProviderUID,
	})
}

func userAuthLogout(c *gin.Context) {
	err := model.DeleteSession(getCurrentProjectDB(c), getSession(c))
	if err != nil {
		_ = c.Error(err)
		abortWithError(c, http.StatusInternalServerError, ErrLogoutFailed)
		return
	}

	responseWithData(c, http.StatusOK, nil)
}

func openCurrentProjectDB(c *gin.Context) (db *gorp.DbMap, err error) {
	project := getCurrentProject(c)

	p, err := model.GetAccountByID(model.GetDB(c), project.Developer, project.Account)
	if err != nil {
		err = fmt.Errorf("get project owner user info failed: %w", err)
		return
	}

	if err = p.LoadPrivateKey(); err != nil {
		err = fmt.Errorf("decode account private key failed: %w", err)
		return
	}

	db, err = initProjectDB(project.DB, p.Key)
	if err != nil {
		err = fmt.Errorf("init project database failed: %w", err)
	}

	return
}

// userSessionInject loads the database, the config and the user of the current project. It refuses
// everyone but the developer while the project is not enabled.
func userSessionInject(c *gin.Context) {
	projectDB, err := openCurrentProjectDB(c)
	if err != nil {
		_ = c.Error(err)
		abortWithError(c, http.StatusInternalServerError, ErrLoadProjectDatabaseFailed)
		return
	}

	_, miscConfig, err := model.GetProjectMiscConfig(projectDB)
	if errors.Is(err, sql.ErrNoRows) {
		// a new project is not enabled
		miscConfig, err = &model.ProjectMiscConfig{}, nil
	}
	if err != nil {
		_ = c.Error(err)
		abortWithError(c, http.StatusInternalServerError, ErrGetProjectConfigFailed)
		return
	}

	c.Set("project_db", projectDB)
	c.Set("project_config", miscConfig)

	// the developer of the project comes with a session of the admin api
	injectSession(c, projectDB, model.GetDB(c))

	if c.IsAborted() {
		return
	}

	// the developer can use the project before it is enabled
	if !miscConfig.IsEnabled() && getDeveloperID(c) != getCurrentProject(c).Developer {
		abortWithError(c, http.StatusForbidden, ErrProjectIsDisabled)
	}
}
