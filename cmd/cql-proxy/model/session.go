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

package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-gorp/gorp/v3"
	"github.com/google/uuid"
)

// Session defines the session object for user/admin.
type Session struct {
	ID       string `db:"id"` // see sessionID
	RawStore []byte `db:"store"`
	Store    gin.H  `db:"-"`
	Created  int64  `db:"created"`
	Expire   int64  `db:"expire"`
}

// Get returns the object with specified key stored in session object.
func (s *Session) Get(key string) (value interface{}, exists bool) {
	value, exists = s.Store[key]
	return
}

// GetInt returns the int value with specified key stored in session object.
func (s *Session) GetInt(key string) (value int64, exists bool) {
	rv, exists := s.Get(key)
	if !exists {
		return
	}

	switch v := rv.(type) {
	case int:
		value = int64(v)
	case int8:
		value = int64(v)
	case int16:
		value = int64(v)
	case int32:
		value = int64(v)
	case int64:
		value = v
	case uint:
		value = int64(v)
	case uint8:
		value = int64(v)
	case uint16:
		value = int64(v)
	case uint32:
		value = int64(v)
	case uint64:
		value = int64(v)
	case float32:
		value = int64(v)
	case float64:
		value = int64(v)
	case bool:
		if v {
			value = 1
		} else {
			value = 0
		}
	case string:
		var err error
		value, err = strconv.ParseInt(v, 10, 64)
		if err != nil {
			exists = false
		}
		return
	default:
		exists = false
	}

	return
}

// GetUint returns the unsigned int value with specified key stored in session object.
func (s *Session) GetUint(key string) (value uint64, exists bool) {
	rv, exists := s.Get(key)
	if !exists {
		return
	}

	switch v := rv.(type) {
	case int:
		value = uint64(v)
	case int8:
		value = uint64(v)
	case int16:
		value = uint64(v)
	case int32:
		value = uint64(v)
	case int64:
		value = uint64(v)
	case uint:
		value = uint64(v)
	case uint8:
		value = uint64(v)
	case uint16:
		value = uint64(v)
	case uint32:
		value = uint64(v)
	case uint64:
		value = uint64(v)
	case float32:
		value = uint64(v)
	case float64:
		value = uint64(v)
	case bool:
		if v {
			value = 1
		} else {
			value = 0
		}
	case string:
		var err error
		value, err = strconv.ParseUint(v, 10, 64)
		if err != nil {
			exists = false
		}
	default:
		exists = false
	}

	return
}

// GetString returns the string value with specified key store in session object.
func (s *Session) GetString(key string) (value string, exists bool) {
	rv, exists := s.Get(key)
	if !exists {
		return
	}

	value = fmt.Sprint(rv)
	return
}

// GetBool returns the bool value with specified key in session object.
func (s *Session) GetBool(key string) (value bool, exists bool) {
	rv, exists := s.Get(key)
	if !exists {
		return
	}

	switch v := rv.(type) {
	case int:
		value = v != 0
	case int8:
		value = v != 0
	case int16:
		value = v != 0
	case int32:
		value = v != 0
	case int64:
		value = v != 0
	case uint:
		value = v != 0
	case uint8:
		value = v != 0
	case uint16:
		value = v != 0
	case uint32:
		value = v != 0
	case uint64:
		value = v != 0
	case float32:
		value = math.Abs(float64(v)) > 0
	case float64:
		value = math.Abs(v) > 0
	case bool:
		value = v
	case string:
		value = len(v) > 0
	default:
		rrv := reflect.ValueOf(rv)

		switch rrv.Kind() {
		case reflect.Array, reflect.Slice, reflect.Map, reflect.Chan:
			value = rrv.Len() > 0
		default:
			exists = false
		}
	}

	return
}

// MustGet returns the value with specified key in session object.
func (s *Session) MustGet(key string) (value interface{}) {
	value, _ = s.Get(key)
	return
}

// MustGetInt returns the int value with specified key in session object.
func (s *Session) MustGetInt(key string) (value int64) {
	value, _ = s.GetInt(key)
	return
}

// MustGetUint returns the unsigned int value with specified key in session object.
func (s *Session) MustGetUint(key string) (value uint64) {
	value, _ = s.GetUint(key)
	return
}

// MustGetString returns the string value with specified key in session object.
func (s *Session) MustGetString(key string) (value string) {
	value, _ = s.GetString(key)
	return
}

// MustGetBool returns the bool value with specified key in session object.
func (s *Session) MustGetBool(key string) (value bool) {
	value, _ = s.GetBool(key)
	return
}

// Deserialize unmarshal session object from bytes form.
func (s *Session) Deserialize() (err error) {
	return json.Unmarshal(s.RawStore, &s.Store)
}

// sessionID returns the ID of the session with this token. The blocks of a database contain each query
// with its arguments, also the ones that only read, so a token must not be in one.
func sessionID(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}

// sessionTable returns the name of the table of sessions, which a project database has as well.
func sessionTable(db *gorp.DbMap) (name string, err error) {
	table, err := db.TableFor(reflect.TypeOf(Session{}), false)
	if err != nil {
		return
	}

	return db.Dialect.QuotedTableForQuery("", table.TableName), nil
}

// NewSession saves a new session with the values of store, removes the expired ones and returns the
// token of the new one.
func NewSession(db *gorp.DbMap, expire int64, store gin.H) (token string, err error) {
	token = uuid.NewString()
	now := time.Now().Unix()
	s := &Session{
		ID:      sessionID(token),
		Created: now,
		Expire:  now + expire,
		Store:   store,
	}

	s.RawStore, err = json.Marshal(s.Store)
	if err != nil {
		err = fmt.Errorf("encode session failed: %w", err)
		return
	}

	table, err := sessionTable(db)
	if err != nil {
		return
	}

	_, err = db.Exec(`DELETE FROM `+table+` WHERE "expire" <= ?`, now)
	if err != nil {
		err = fmt.Errorf("remove expired sessions failed: %w", err)
		return
	}

	err = db.Insert(s)
	if err != nil {
		err = fmt.Errorf("new session failed: %w", err)
	}

	return
}

// GetSession returns session object of specified token, or sql.ErrNoRows if it does not exist or has
// expired.
func GetSession(db *gorp.DbMap, token string) (s *Session, err error) {
	table, err := sessionTable(db)
	if err != nil {
		return
	}

	err = db.SelectOne(&s,
		`SELECT * FROM `+table+` WHERE "id" = ? AND "expire" > ? LIMIT 1`, sessionID(token), time.Now().Unix())
	if err != nil {
		err = fmt.Errorf("get session failed: %w", err)
		return
	}
	err = s.Deserialize()
	if err != nil {
		err = fmt.Errorf("decode session failed: %w", err)
		return
	}

	return
}

// DeleteSession removes select session in database.
func DeleteSession(db *gorp.DbMap, s *Session) (err error) {
	_, err = db.Delete(s)
	if err != nil {
		err = fmt.Errorf("remove session failed: %w", err)
	}
	return
}
