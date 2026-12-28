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
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

type object = map[string]interface{}

// flatten collects the field values that a filter, an update or an insert asks
// for, whichever rule or query they come from.
func flatten(q object) object {
	res := object{}
	merge := func(o object) {
		for k, v := range flatten(o) {
			res[k] = v
		}
	}
	for k, v := range q {
		switch k {
		case "$and":
			for _, o := range v.([]interface{}) {
				merge(o.(object))
			}
		case "$set":
			merge(v.(object))
		default:
			res[k] = v
		}
	}
	return res
}

func TestEnforceRules(t *testing.T) {
	// variables are replaced in the rules, never in the request
	request := object{"q": "$user_id"}
	filter := func(qt RuleQueryType) func(*Rules, string, string, object) (object, error) {
		return func(r *Rules, uid, state string, vars object) (object, error) {
			return r.EnforceRulesOnFilter(request, uid, state, vars, qt)
		}
	}
	enforcers := map[string]func(r *Rules, uid, state string, vars object) (object, error){
		"find":          filter(RuleQueryFind),
		"count":         filter(RuleQueryCount),
		"remove":        filter(RuleQueryRemove),
		"update.filter": filter(RuleQueryUpdate),
		"update.update": func(r *Rules, uid, state string, vars object) (object, error) {
			return r.EnforceRulesOnUpdate(request, uid, state, vars)
		},
		"insert": func(r *Rules, uid, state string, vars object) (object, error) {
			return r.EnforceRulesOnInsert(request, uid, state, vars)
		},
	}

	// User 1 is logged in, has no name and is in the groups a and b. added is what
	// the rules add to the query, nil if they deny it.
	cases := []struct {
		name, rules, uid string
		added            object
	}{
		{"denied state", `{"s:anonymous": null}`, "", nil},
		{"denied other state", `{"s:anonymous": null}`, "1", nil},
		{"allowed other state", `{"s:anonymous": {}}`, "1", nil},
		{"allowed group of others", `{"g:c": {}}`, "1", nil},
		{"allowed other user", `{"u:2": {}}`, "1", nil},
		{"denied group", `{"s:logged_in": {}, "g:a": null}`, "1", nil},
		{"denied group of others", `{"g:c": null, "default": {"d": "default"}}`, "1", object{"d": "default"}},
		{"denied user", `{"s:logged_in": {}, "u:1": null}`, "1", nil},
		{"state condition", `{"s:anonymous": {"s": "state"}}`, "", object{"s": "state"}},
		{"state, group and user conditions",
			`{"s:logged_in": {"s": "state"}, "g:a": {"g": "group"}, "u:1": {"u": "user"}, "default": null}`,
			"1", object{"s": "state", "g": "group", "u": "user"}},
		{"null default", `{"default": null}`, "", nil},
		{"empty default", `{"default": {}}`, "", object{}},
		{"default condition", `{"default": {"d": "default"}}`, "", object{"d": "default"}},
		{"null default and a state condition", `{"default": null, "s:anonymous": {"s": "state"}}`,
			"", object{"s": "state"}},
		{"null default and an empty state rule", `{"default": null, "s:anonymous": {}}`,
			"", object{}},
		{"default condition and a group condition",
			`{"default": {"d": "default"}, "g:a": {"g": "group"}}`,
			"1", object{"g": "group"}},
		{"conditions of two groups", `{"g:b": {"g": "b"}, "g:a": {"g": "a"}}`, "1", object{"g": "b"}},
		{"variable", `{"default": {"owner": "$user_id"}}`, "1", object{"owner": 1}},
		{"variable in a list", `{"default": {"owner": {"$in": ["$user_id"]}}}`,
			"1", object{"owner": object{"$in": []interface{}{1}}}},
		{"variable of an anonymous caller", `{"default": {"owner": "$user_id"}}`, "", nil},
		{"variable without a value", `{"default": {"owner": "$user_name"}}`, "1", nil},
		{"variable without a value in a list", `{"default": {"owner": {"$in": ["$user_name"]}}}`, "1", nil},
		{"unknown variable", `{"default": {"owner": "$unknown"}}`, "", object{"owner": "$unknown"}},
		{"variable name without $", `{"default": {"owner": "user_id"}}`,
			"", object{"owner": "user_id"}},
		{"empty string", `{"default": {"owner": ""}}`, "", object{"owner": ""}},
	}

	// What the rules of a table do not mention is refused, but a table without any is open.
	for _, c := range []struct {
		rules   string
		allowed []string
	}{
		{`null`, []string{"count", "find", "insert", "remove", "update.filter", "update.update"}},
		{`{"find": {}, "update": {}}`, []string{"count", "find", "insert", "remove", "update.filter", "update.update"}},
		{`{"find": {"default": {}}}`, []string{"find", "update.update"}},
		{`{"insert": {"default": {}}, "count": {"default": {}}}`, []string{"count", "insert", "update.update"}},
		{`{"remove": {"default": {}}}`, []string{"remove", "update.update"}},
		// an update needs both, and the filter alone allows it
		{`{"update": {"filter": {"default": {}}}}`, []string{"update.filter", "update.update"}},
		{`{"update": {"update": {"default": {}}}}`, []string{"update.update"}},
		{`{"find": {"default": null}}`, []string{"update.update"}},
	} {
		Convey("allowed by "+c.rules, t, func() {
			r, err := CompileRules(json.RawMessage(c.rules), nil)
			So(err, ShouldBeNil)
			var allowed []string
			for query, enforce := range enforcers {
				if _, err = enforce(r, "", UserStateAnonymous, nil); err == nil {
					allowed = append(allowed, query)
				}
			}
			slices.Sort(allowed)
			So(allowed, ShouldResemble, c.allowed)
		})
	}

	for query, enforce := range enforcers {
		for _, c := range cases {
			Convey(fmt.Sprintf("%s: %s", query, c.name), t, func() {
				// every other query type denies everybody
				q := map[string]json.RawMessage{}
				for other := range enforcers {
					q[other] = json.RawMessage(`{"s:anonymous": null, "s:logged_in": null}`)
				}
				q[query] = json.RawMessage(c.rules)
				raw, err := json.Marshal(object{
					"find":   q["find"],
					"count":  q["count"],
					"remove": q["remove"],
					"insert": q["insert"],
					"update": object{"filter": q["update.filter"], "update": q["update.update"]},
				})
				So(err, ShouldBeNil)
				r, err := CompileRules(raw, map[string][]int64{"b": {1}, "a": {1}, "c": {2}, "empty": {}})
				So(err, ShouldBeNil)

				state, vars := UserStateAnonymous, object{"user_id": nil, "user_name": nil}
				if c.uid != "" {
					state, vars["user_id"] = UserStateLoggedIn, 1
				}
				res, err := enforce(r, c.uid, state, vars)
				if c.added == nil {
					So(err, ShouldNotBeNil)
					return
				}
				So(err, ShouldBeNil)

				expected := object{"q": "$user_id"}
				for k, v := range c.added {
					expected[k] = v
				}
				So(flatten(res), ShouldResemble, expected)
			})
		}
	}
}

func TestCompileRules(t *testing.T) {
	groups := map[string][]int64{"staff": {}}

	for _, c := range []struct {
		rules string
		valid bool
	}{
		{`null`, true},
		{`{"find": {"g:staff": {}, "default": null}, "update": {"filter": {"default": null}}}`, true},
		{`{"find": {"g:unknown": {}}}`, false},
		{`{"find": {"s:ANONYMOUS": null}}`, true},
		{`{"update": {"update": {"default": {"$set": {"a": 5}, "$inc": {"b": 1}}}}}`, true},
		// the order of a map would decide which one applies
		{`{"find": {"s:anonymous": null, "s:ANONYMOUS": {}}}`, false},
		{`{"update": {"update": {"default": {"$set": {"a": 5}, "$inc": {"a": 1}}}}}`, false},
		// these would leave the table open
		{``, false},
		{`false`, false},
		{`{"delete": {"default": null}}`, false},
		{`{"update": {"default": null}}`, false},
	} {
		Convey("rules: "+c.rules, t, func() {
			_, err := CompileRules(json.RawMessage(c.rules), groups)
			So(err == nil, ShouldEqual, c.valid)
		})
	}
}
