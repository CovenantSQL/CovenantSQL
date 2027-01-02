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
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestTrimDSNScheme(t *testing.T) {
	Convey("The database ID is kept whole, whatever its first digits are", t, func() {
		for _, digit := range "0123456789abcdef" {
			dbID := strings.Repeat(string(digit), 64)
			for _, scheme := range []string{"covenantsql://", "cql://"} {
				id, ok := trimDSNScheme(scheme + dbID)
				So(ok, ShouldBeTrue)
				So(id, ShouldEqual, dbID)
			}
		}
	})
	Convey("A dsn that does not start with covenantsql:// or cql:// is refused", t, func() {
		for _, dsn := range []string{"", strings.Repeat("e", 64), "covenantsql:" + strings.Repeat("e", 64)} {
			_, ok := trimDSNScheme(dsn)
			So(ok, ShouldBeFalse)
		}
	})
}

func TestParseAddress(t *testing.T) {
	Convey("A whole address is parsed", t, func() {
		s := strings.Repeat("0123456789abcdef", 4)
		addr, err := parseAddress(s)
		So(err, ShouldBeNil)
		So(addr.String(), ShouldEqual, s)
	})
	Convey("Anything else is refused", t, func() {
		for _, s := range []string{"", "e", strings.Repeat("e", 63), strings.Repeat("e", 65), strings.Repeat("g", 64)} {
			_, err := parseAddress(s)
			So(err, ShouldNotBeNil)
		}
	})
}
