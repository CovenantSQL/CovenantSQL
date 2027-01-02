/*
 * Copyright 2018-2019 The CovenantSQL Authors.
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
	"flag"
	"fmt"
	"strings"

	"github.com/CovenantSQL/CovenantSQL/client"
	"github.com/CovenantSQL/CovenantSQL/crypto/hash"
	"github.com/CovenantSQL/CovenantSQL/proto"
	"github.com/CovenantSQL/CovenantSQL/types"
)

var (
	toUser    string
	toDSN     string
	amount    uint64
	tokenType string
)

// CmdTransfer is cql transfer command entity.
var CmdTransfer = &Command{
	UsageLine: "cql transfer [common params] [-wait-tx-confirm] [-to-user wallet | -to-dsn dsn] [-amount count] [-token token_type]",
	Short:     "transfer token to target account",
	Long: `
Transfer transfers your token to the target account or database.
The command arguments are target wallet address(or dsn), amount of token, and token type.
e.g.
    cql transfer -to-user=43602c17adcc96acf2f68964830bb6ebfbca6834961c0eca0915fcc5270e0b40 -amount=100 -token=Particle

Since CovenantSQL is built on top of the blockchain, you need to wait for the transaction
confirmation before the transfer takes effect.
e.g.
    cql transfer -wait-tx-confirm -to-dsn="covenantsql://xxxx" -amount=100 -token=Particle
`,
	Flag:       flag.NewFlagSet("Transfer params", flag.ExitOnError),
	CommonFlag: flag.NewFlagSet("Common params", flag.ExitOnError),
	DebugFlag:  flag.NewFlagSet("Debug params", flag.ExitOnError),
}

func init() {
	CmdTransfer.Run = runTransfer

	addCommonFlags(CmdTransfer)
	addConfigFlag(CmdTransfer)
	addWaitFlag(CmdTransfer)
	CmdTransfer.Flag.StringVar(&toUser, "to-user", "", "Target address of an user account to transfer token")
	CmdTransfer.Flag.StringVar(&toDSN, "to-dsn", "", "Target database dsn to transfer token")
	CmdTransfer.Flag.Uint64Var(&amount, "amount", 0, "Token account to transfer")
	CmdTransfer.Flag.StringVar(&tokenType, "token", "", "Token type to transfer, e.g. Particle, Wave")
}

// trimDSNScheme returns what follows covenantsql:// or cql:// in a dsn, and whether the dsn starts so.
func trimDSNScheme(dsn string) (id string, ok bool) {
	if id, ok = strings.CutPrefix(dsn, client.DBScheme+"://"); ok {
		return
	}
	return strings.CutPrefix(dsn, client.DBSchemeAlias+"://")
}

// parseAddress parses the address of an account or a database. It refuses a shortened one, which
// hash.NewHashFromStr would pad with zeros to another address.
func parseAddress(s string) (addr proto.AccountAddress, err error) {
	if len(s) != hash.MaxHashStringSize {
		err = fmt.Errorf("address %q has %d digits instead of %d", s, len(s), hash.MaxHashStringSize)
		return
	}
	h, err := hash.NewHashFromStr(s)
	if err != nil {
		return
	}
	return proto.AccountAddress(*h), nil
}

func runTransfer(cmd *Command, args []string) {
	commonFlagsInit(cmd)

	if len(args) > 0 || (toUser == "" && toDSN == "") || tokenType == "" {
		ConsoleLog.Error("transfer command need to-user(or to-dsn) address and token type as param")
		SetExitStatus(1)
		printCommandHelp(cmd)
		Exit()
	}
	if toUser != "" && toDSN != "" {
		ConsoleLog.Error("transfer command accepts either to-user or to-dsn as param")
		SetExitStatus(1)
		printCommandHelp(cmd)
		Exit()
	}

	unit := types.FromString(tokenType)
	if !unit.Listed() {
		ConsoleLog.Error("transfer token failed: invalid token type")
		SetExitStatus(1)
		return
	}

	addr := toUser
	if toDSN != "" {
		var ok bool
		if addr, ok = trimDSNScheme(toDSN); !ok {
			ConsoleLog.Error("transfer token failed: invalid dsn provided, use address start with 'covenantsql://'")
			SetExitStatus(1)
			return
		}
	}

	targetAccount, err := parseAddress(addr)
	if err != nil {
		ConsoleLog.WithError(err).Error("target account address is not valid")
		SetExitStatus(1)
		return
	}

	configInit()

	txHash, err := client.TransferToken(targetAccount, amount, unit)
	if err != nil {
		ConsoleLog.WithError(err).Error("transfer token failed")
		SetExitStatus(1)
		return
	}

	if waitTxConfirmation {
		err = wait(txHash)
		if err != nil {
			ConsoleLog.WithError(err).Error("transfer token failed")
			SetExitStatus(1)
			return
		}
	}

	ConsoleLog.Info("succeed in sending transaction to CovenantSQL")
}
