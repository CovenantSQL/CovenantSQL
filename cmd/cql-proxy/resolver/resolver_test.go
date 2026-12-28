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

package resolver

import (
	"database/sql"
	"encoding/json"
	"testing"

	_ "github.com/CovenantSQL/go-sqlite3-encrypt"
	. "github.com/smartystreets/goconvey/convey"
)

func TestLogicOperators(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // every connection has its own memory database
	if _, err = db.Exec(`CREATE TABLE t (a, b, ab);
		INSERT INTO t VALUES (1, 1, '11'), (1, 2, '12'), (2, 1, '21'), (2, 2, '22'),
			(1, NULL, '1-'), (2, NULL, '2-')`); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ filter, rows string }{
		{`{"$and": [{"a": 1}, {"b": 1}]}`, "11"},
		{`{"$or": [{"a": 1}, {"b": 1}]}`, "1- 11 12 21"},
		{`{"$nor": [{"a": 1}, {"b": 1}]}`, "22"},
		{`{"$nor": [{"a": 1}]}`, "2- 21 22"},
		{`{"$and": [{}, {"a": 1}]}`, "1- 11 12"},
		{`{"$or": [{}, {"a": 1}]}`, "1- 11 12 2- 21 22"},
		{`{"$nor": [{}, {"a": 1}]}`, ""},
		{`{"$and": [{}]}`, "1- 11 12 2- 21 22"},
		{`{"$or": [{}]}`, "1- 11 12 2- 21 22"},
		{`{"$nor": [{}]}`, ""},
		// NULL compares as in SQL, neither equal nor unequal
		{`{"$nor": [{"a": 1, "b": 1}]}`, "12 2- 21 22"},
		{`{"$nor": [{"b": 1}]}`, "12 22"},
		{`{"b": {"$not": {"$eq": 1}}}`, "12 22"},
		{`{"b": {"$ne": 1}}`, "12 22"},
		{`{"b": {"$nin": [1]}}`, "12 22"},
		{`{"$and": []}`, "error"},
		{`{"$or": []}`, "error"},
		{`{"$nor": []}`, "error"},
	} {
		Convey(c.filter, t, func() {
			var filter map[string]interface{}
			So(json.Unmarshal([]byte(c.filter), &filter), ShouldBeNil)
			stmt, args, _, err := Find("t", FieldMap{"a": true, "b": true, "ab": true}, filter,
				object{"ab": 1}, object{"ab": 1}, nil, nil)
			if c.rows == "error" {
				So(err, ShouldNotBeNil)
				return
			}
			So(err, ShouldBeNil)

			var rows string
			So(db.QueryRow(`SELECT IFNULL(GROUP_CONCAT(ab, ' '), '') FROM (`+stmt+`)`, args...).
				Scan(&rows), ShouldBeNil)
			So(rows, ShouldEqual, c.rows)
		})
	}
}

func TestUpdateFields(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // every connection has its own memory database

	for _, c := range []struct{ update, row string }{
		{`{"a": 5}`, "5 2 3"},
		{`{"a": 5, "b": 6}`, "5 6 3"},
		{`{"$set": {"a": 5}, "$inc": {"b": 1, "c": 1}}`, "5 3 4"},
		{`{"$set": {"a": 5}, "$inc": {"a": 1}}`, "error"},
	} {
		Convey(c.update, t, func() {
			_, err := db.Exec(`DROP TABLE IF EXISTS t; CREATE TABLE t (a INTEGER, b INTEGER, c INTEGER);
				INSERT INTO t VALUES (1, 2, 3)`)
			So(err, ShouldBeNil)

			var update map[string]interface{}
			So(json.Unmarshal([]byte(c.update), &update), ShouldBeNil)
			stmt, args, _, err := Update("t", FieldMap{"a": true, "b": true, "c": true}, nil, update, false)
			if c.row == "error" {
				So(err, ShouldNotBeNil)
				return
			}
			So(err, ShouldBeNil)
			_, err = db.Exec(stmt, args...)
			So(err, ShouldBeNil)

			var row string
			So(db.QueryRow(`SELECT a || ' ' || b || ' ' || c FROM t`).Scan(&row), ShouldBeNil)
			So(row, ShouldEqual, c.row)
		})
	}
}
