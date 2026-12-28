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

package resolver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// RuleQueryType defines the rule query type enum.
type RuleQueryType uint16

const (
	// RuleQueryInsert defines the insert type query.
	RuleQueryInsert RuleQueryType = iota
	// RuleQueryUpdate defines the update type query.
	RuleQueryUpdate
	// RuleQueryFind defines the find type query.
	RuleQueryFind
	// RuleQueryRemove defines the remove type query.
	RuleQueryRemove
	// RuleQueryCount defines the count type query.
	RuleQueryCount
)

const (
	// UserStateAnonymous defines anonymous user state.
	UserStateAnonymous = "anonymous"
	// UserStateLoggedIn defines logged in user state .
	UserStateLoggedIn = "logged_in"
	// UserStateWaitSignUpConfirm defines signed up user state.
	UserStateWaitSignUpConfirm = "sign_up"
	// UserStatePreRegistered defines developer manually pre-registered user state/.
	UserStatePreRegistered = "pre_register"
	// UserStateDisabled defines disabled user state.
	UserStateDisabled = "disabled"
)

// use various helper types
type enforceObject = map[string]interface{}
type queryEnforces = map[string]enforceObject // first dim is group/user/default def, second dim is enforce desc
type updateQueryEnforces struct {
	Filter queryEnforces `json:"filter"`
	Update queryEnforces `json:"update"`
}
type tableEnforces struct {
	Find   queryEnforces       `json:"find"`
	Count  queryEnforces       `json:"count"`
	Remove queryEnforces       `json:"remove"`
	Update updateQueryEnforces `json:"update"`
	Insert queryEnforces       `json:"insert"`
}

// Rules defines the rules of a table for further enforce execution.
type Rules struct {
	groups      map[string][]int64
	rules       map[RuleQueryType]*QueryRules
	updateRules *QueryRules
}

// QueryRules defines rules for specified query type.
type QueryRules struct {
	groupRules     map[string]map[string]interface{}
	userRules      map[string]map[string]interface{}
	userStateRules map[string]map[string]interface{}
	defaultRules   map[string]interface{} // worked as deny all, allow all
}

type updateMergeItem struct {
	op       string
	argument interface{}
}

// CompileRules compiles the rules of a table, groups holds the user IDs of each group.
func CompileRules(rules json.RawMessage, groups map[string][]int64) (r *Rules, err error) {
	var enforces tableEnforces
	// a misspelled query type could leave its queries open
	d := json.NewDecoder(bytes.NewReader(rules))
	d.DisallowUnknownFields()
	if err = d.Decode(&enforces); err != nil {
		return
	}

	r = &Rules{
		groups: groups,
		rules:  make(map[RuleQueryType]*QueryRules),
	}

	// A table without any rules is open to everyone. One with rules refuses what they do not cover.
	open := len(enforces.Find)+len(enforces.Count)+len(enforces.Remove)+len(enforces.Insert)+
		len(enforces.Update.Filter)+len(enforces.Update.Update) == 0

	r.rules[RuleQueryFind], err = compileQueryEnforces(groups, enforces.Find, open)
	if err != nil {
		return
	}
	r.rules[RuleQueryCount], err = compileQueryEnforces(groups, enforces.Count, open)
	if err != nil {
		return
	}
	r.rules[RuleQueryRemove], err = compileQueryEnforces(groups, enforces.Remove, open)
	if err != nil {
		return
	}
	r.rules[RuleQueryInsert], err = compileQueryEnforces(groups, enforces.Insert, open)
	if err != nil {
		return
	}
	r.rules[RuleQueryUpdate], err = compileQueryEnforces(groups, enforces.Update.Filter, open)
	if err != nil {
		return
	}
	// An update has to pass both. Without any rules for the values, the filter alone decides, and the
	// caller can set any value.
	r.updateRules, err = compileQueryEnforces(groups, enforces.Update.Update, len(enforces.Update.Update) == 0)
	if err != nil {
		return
	}

	err = validateUpdateRules(r.updateRules)

	return
}

// compileQueryEnforces compiles the rules of a query type, open tells whether it allows a user that no
// rule matches if there is no default.
func compileQueryEnforces(groups map[string][]int64, enforces queryEnforces, open bool) (
	queryRules *QueryRules, err error) {
	queryRules = &QueryRules{
		groupRules:     make(map[string]map[string]interface{}),
		userRules:      make(map[string]map[string]interface{}),
		userStateRules: make(map[string]map[string]interface{}),
	}
	if open {
		queryRules.defaultRules = make(map[string]interface{})
	}

	for enforceSubject, enforceObject := range enforces {
		switch {
		case strings.HasPrefix(enforceSubject, "g:"):
			groupName := enforceSubject[2:]

			if groupName == "" {
				err = errors.New("invalid empty group name")
				return
			}

			if _, ok := groups[groupName]; !ok {
				// invalid group
				err = fmt.Errorf("%s: unknown group", groupName)
				return
			}

			queryRules.groupRules[groupName] = enforceObject
		case strings.HasPrefix(enforceSubject, "u:"):
			userName := enforceSubject[2:]

			if userName == "" {
				err = errors.New("invalid empty user name")
				return
			}

			queryRules.userRules[userName] = enforceObject
		case strings.HasPrefix(enforceSubject, "s:"):
			userState := strings.ToLower(enforceSubject[2:])

			switch userState {
			case UserStateAnonymous:
			case UserStateLoggedIn:
			case UserStateWaitSignUpConfirm:
			case UserStatePreRegistered:
			case UserStateDisabled:
			default:
				err = fmt.Errorf("invalid user state %s", userState)
				return
			}

			if _, ok := queryRules.userStateRules[userState]; ok {
				err = fmt.Errorf("%s: duplicate user state", userState)
				return
			}

			queryRules.userStateRules[userState] = enforceObject
		case enforceSubject == "default":
			queryRules.defaultRules = enforceObject
		default:
			// invalid enforce type
			err = fmt.Errorf("%s: invalid enforce type", enforceSubject)
			return
		}
	}

	return
}

// EnforceRulesOnFilter combines filter and rules to new filter object.
func (r *Rules) EnforceRulesOnFilter(f map[string]interface{},
	uid string, userState string, vars map[string]interface{}, qt RuleQueryType) (
	filter map[string]interface{}, err error) {
	resultRules, err := r.findRulesToApply(r.rules[qt], uid, userState, vars)
	if err != nil {
		return
	}

	var resultAndSubExpr []interface{}

	for _, r := range resultRules {
		resultAndSubExpr = append(resultAndSubExpr, r)
	}

	resultAndSubExpr = append(resultAndSubExpr, f)

	filter = map[string]interface{}{
		"$and": resultAndSubExpr,
	}

	return
}

// EnforceRulesOnUpdate combines update and rules to new update object.
func (r *Rules) EnforceRulesOnUpdate(d map[string]interface{},
	uid string, userState string, vars map[string]interface{}) (update map[string]interface{}, err error) {
	resultRules, err := r.findRulesToApply(r.updateRules, uid, userState, vars)
	if err != nil {
		return
	}

	return mergeUpdate(append([]map[string]interface{}{d}, resultRules...)...)
}

// EnforceRulesOnInsert combines insert and rules to new insert data object.
func (r *Rules) EnforceRulesOnInsert(d map[string]interface{},
	uid string, userState string, vars map[string]interface{}) (insert map[string]interface{}, err error) {
	resultRules, err := r.findRulesToApply(r.rules[RuleQueryInsert], uid, userState, vars)
	if err != nil {
		return
	}

	return mergeInsert(append([]map[string]interface{}{d}, resultRules...)...), nil
}

// findRulesToApply returns the rules of a user with their variables replaced.
func (r *Rules) findRulesToApply(queryRules *QueryRules, uid string, userState string,
	vars map[string]interface{}) (resultRules []map[string]interface{}, err error) {
	// state rule
	if rule, ok := queryRules.userStateRules[userState]; ok {
		if rule == nil {
			err = fmt.Errorf("permission denied of user state %s", userState)
			return
		}

		resultRules = append(resultRules, rule)
	}

	// group rules
	id, _ := strconv.ParseInt(uid, 10, 64) // no group has the 0 of an anonymous caller

	for _, g := range slices.Sorted(maps.Keys(queryRules.groupRules)) {
		if slices.Contains(r.groups[g], id) {
			rule := queryRules.groupRules[g]
			if rule == nil {
				err = fmt.Errorf("permission denied of be in group %s", g)
				return
			}

			resultRules = append(resultRules, rule)
		}
	}

	// user rule
	if rule, ok := queryRules.userRules[uid]; ok {
		if rule == nil {
			err = errors.New("permission denied of user rule")
			return
		}

		resultRules = append(resultRules, rule)
	}

	// nothing yet founded, apply to default rules
	if len(resultRules) == 0 {
		if queryRules.defaultRules == nil {
			err = errors.New("permission denied of default rule")
			return
		}

		resultRules = append(resultRules, queryRules.defaultRules)
	}

	for i, rule := range resultRules {
		if resultRules[i], err = InjectMagicVars(rule, vars); err != nil {
			return
		}
	}

	return
}

func validateUpdateRules(rules *QueryRules) (err error) {
	if rules == nil {
		return
	}

	for _, stateRules := range rules.userStateRules {
		_, err = mergeUpdate(stateRules)
		if err != nil {
			return
		}
	}

	for _, groupRules := range rules.groupRules {
		_, err = mergeUpdate(groupRules)
		if err != nil {
			return
		}
	}

	for _, userRules := range rules.userRules {
		_, err = mergeUpdate(userRules)
		if err != nil {
			return
		}
	}

	_, err = mergeUpdate(rules.defaultRules)

	return
}

func mergeInsert(q ...map[string]interface{}) (o map[string]interface{}) {
	if len(q) == 0 {
		return
	}
	o = make(map[string]interface{})

	for _, d := range q {
		for k, v := range d {
			o[k] = v
		}
	}

	return
}

func mergeUpdate(q ...map[string]interface{}) (o map[string]interface{}, err error) {
	if len(q) == 0 {
		return
	}

	result := make(map[string]*updateMergeItem) // field, operator, argument

	for _, d := range q {
		var (
			useDollarOp  bool
			useNormalSet bool
			fields       = make(map[string]bool)
		)
		for k, v := range d {
			if strings.HasPrefix(k, "$") {
				if useNormalSet {
					err = errors.New("could not use both normal field update and $ prefixed ops")
					return
				}
				useDollarOp = true
			} else {
				if useDollarOp {
					err = errors.New("could not use both normal field update and $ prefixed ops")
					return
				}
				useNormalSet = true
			}

			if useDollarOp {
				switch {
				case k == "$currentDate" || k == "$inc" || k == "$max" || k == "$min" || k == "$mul" || k == "$set":
					var (
						ov map[string]interface{}
						ok bool
					)

					if ov, ok = v.(map[string]interface{}); !ok {
						err = fmt.Errorf("$ operator needs object argument")
						return
					}

					for field, argument := range ov {
						if fields[field] {
							err = fmt.Errorf("more than one operator for field %s", field)
							return
						}
						fields[field] = true

						result[field] = &updateMergeItem{
							op:       k,
							argument: argument,
						}
					}
				case k == "$comment":
					// ignore
				case strings.HasPrefix(k, "$"):
					err = fmt.Errorf("invalid operator %s", k)
					return
				}
			} else if useNormalSet {
				result[k] = &updateMergeItem{
					op:       "$set",
					argument: v,
				}
			}
		}
	}

	// convert result to query object
	o = make(map[string]interface{}, 6) // $currentDate/$inc/$max/$min/$mul/$set

	for field, item := range result {
		var (
			opArgs interface{}
			ok     bool
		)
		if opArgs, ok = o[item.op]; !ok {
			opArgs = make(map[string]interface{})
			o[item.op] = opArgs
		}
		ov := opArgs.(map[string]interface{})
		ov[field] = item.argument
	}

	return
}
