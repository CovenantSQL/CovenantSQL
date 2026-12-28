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
	"fmt"
	"strings"
)

// InjectMagicVars replaces the variables symbol in query to real value. It fails if the caller has
// no value for a variable, like an anonymous one for $user_id.
func InjectMagicVars(q map[string]interface{}, vars map[string]interface{}) (
	injectedQuery map[string]interface{}, err error) {
	injectedQuery = make(map[string]interface{}, len(q))

	for k, v := range q {
		if injectedQuery[k], err = processInject(v, vars); err != nil {
			return
		}
	}

	return
}

func processInject(v interface{}, vars map[string]interface{}) (r interface{}, err error) {
	switch rv := v.(type) {
	case []interface{}:
		subQueryList := make([]interface{}, len(rv))

		for i, ov := range rv {
			if subQueryList[i], err = processInject(ov, vars); err != nil {
				return
			}
		}

		return subQueryList, nil
	case map[string]interface{}:
		return InjectMagicVars(rv, vars)
	case string:
		if name, ok := strings.CutPrefix(rv, "$"); ok {
			if injectedVar, ok := vars[name]; ok {
				if injectedVar == nil {
					err = fmt.Errorf("permission denied without a value for %s", rv)
				}

				return injectedVar, err
			}
		}
	}

	// let it be
	return v, nil
}
