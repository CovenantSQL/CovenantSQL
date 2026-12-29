/*
 * Copyright 2018 The CovenantSQL Authors.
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

package interfaces

import (
	"database/sql"
)

// Storage is the interface implemented by an object that returns standard *sql.DB as Reader or
// Writer and can be closed by Close. Seq returns the sequence that was stored in it when it was
// opened.
type Storage interface {
	Reader() *sql.DB
	Writer() *sql.DB
	Seq() uint64
	Close() error
}
