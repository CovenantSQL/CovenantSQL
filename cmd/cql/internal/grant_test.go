/*
 * Copyright 2027 The CovenantSQL Authors.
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

package internal

import (
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/types"
)

func TestParsePermission(t *testing.T) {
	Convey("Roles and JSON objects are parsed", t, func() {
		for s, expected := range map[string]userPermPayload{
			"Read":            {Role: types.Read},
			"Read, Write":     {Role: types.ReadWrite},
			"Admin":           {Role: types.Admin},
			"void":            {Role: types.Void},
			`{"role":"Read"}`: {Role: types.Read},
			` {"Role":"Read,Write","patterns":["SELECT 1","SELECT 2"]} `: {
				Role:     types.ReadWrite,
				Patterns: []string{"SELECT 1", "SELECT 2"},
			},
			`{"patterns":["SELECT 1"]}`: {Role: types.Void, Patterns: []string{"SELECT 1"}},
		} {
			p, err := parsePermission(s)
			So(err, ShouldBeNil)
			So(p, ShouldResemble, expected)
		}
	})
	Convey("Anything else is refused, even with the name of a role between commas", t, func() {
		for _, s := range []string{
			"null",
			"Read,Wrte",
			`{"role":"","patterns":["SELECT 1"]}`,
			`{"role":"read","patterns":["SELECT 1"]}`,
			`[{"role":"Read","patterns":["SELECT Id, Read, Title FROM Books"]}]`,
			`"role":"Read","patterns":["SELECT Id, Read, Title FROM Books"]}`,
			`{"role":"Read","pattern":["SELECT 1"]}`,
			`{"role":"Read","pattern":["SELECT Id, Read, Title FROM Books"]}`,
			`{"role":"Read","patterns":["SELECT Id, Read, Title FROM Books"]`,
			`{"role":"Read"} {"patterns":["SELECT Id, Read, Title FROM Books"]}`,
			`{"role":"Read","patterns":"SELECT Id, Read, Title FROM Books"}`,
		} {
			_, err := parsePermission(s)
			So(err, ShouldNotBeNil)
		}
	})
}
