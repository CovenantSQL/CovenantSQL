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

package blockproducer

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	sqlite3 "github.com/CovenantSQL/go-sqlite3-encrypt"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/types"
)

func TestLoadHeadsInOrder(t *testing.T) {
	Convey("The heads should be loaded in the order of their storage", t, func() {
		st, err := openStorage(filepath.Join(t.TempDir(), "chain.db"))
		So(err, ShouldBeNil)
		defer st.Close()

		begin := time.Now().UTC()
		genesis := &types.BPBlock{
			SignedHeader: types.BPSignedHeader{BPHeader: types.BPHeader{Timestamp: begin}},
		}
		So(genesis.SetHash(), ShouldBeNil)
		sps := []storageProcedure{addBlock(0, genesis)}
		var stored, loaded []hash.Hash
		for i := 1; i <= 20; i++ {
			b := &types.BPBlock{SignedHeader: types.BPSignedHeader{BPHeader: types.BPHeader{
				ParentHash: *genesis.BlockHash(),
				Timestamp:  begin.Add(time.Duration(i) * time.Second),
			}}}
			So(b.SetHash(), ShouldBeNil)
			sps = append(sps, addBlock(uint32(i), b))
			stored = append(stored, *b.BlockHash())
		}
		So(store(st, sps, nil), ShouldBeNil)

		_, heads, err := loadBlocks(st, *genesis.BlockHash())
		So(err, ShouldBeNil)
		for _, v := range heads {
			loaded = append(loaded, v.hash)
		}
		So(loaded, ShouldResemble, stored)
	})
}

func TestLoadDamagedDatabase(t *testing.T) {
	Convey("Given the database of a block producer", t, func() {
		file := filepath.Join(t.TempDir(), "chain.db")
		st, err := openStorage(file)
		So(err, ShouldBeNil)
		genesis := &types.BPBlock{
			SignedHeader: types.BPSignedHeader{BPHeader: types.BPHeader{Timestamp: time.Now().UTC()}},
		}
		So(genesis.SetHash(), ShouldBeNil)
		So(store(st, []storageProcedure{
			addBlock(0, genesis), updateIrreversible(genesis.SignedHeader.DataHash),
		}, nil), ShouldBeNil)
		_, _, _, _, err = loadDatabase(st)
		So(err, ShouldBeNil)

		for _, table := range []string{"blocks", "accounts", "shardChain", "provider", "txPool"} {
			Convey("It should not load without the table "+table, func() {
				var page int
				So(st.Reader().QueryRow(
					`SELECT "rootpage" FROM "sqlite_master" WHERE "name" = ?`, table,
				).Scan(&page), ShouldBeNil)
				So(st.Close(), ShouldBeNil)

				// Overwrite the first page of the table
				data, err := os.ReadFile(file)
				So(err, ShouldBeNil)
				size := int(binary.BigEndian.Uint16(data[16:]))
				clear(data[(page-1)*size : page*size])
				So(os.WriteFile(file, data, 0600), ShouldBeNil)

				st, err = openStorage(file)
				So(err, ShouldBeNil)
				_, _, _, _, err = loadDatabase(st)
				var sqliteErr sqlite3.Error
				So(errors.As(err, &sqliteErr), ShouldBeTrue)
				So(sqliteErr.Code, ShouldEqual, sqlite3.ErrCorrupt)
			})
		}

		Reset(func() { So(st.Close(), ShouldBeNil) })
	})
}
