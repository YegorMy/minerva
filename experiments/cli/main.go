// Package cli dispatches laboratory tools in process over the product packages.
package cli

import (
	"aluna/minerva/experiments/cli/e1"
	evalcli "aluna/minerva/experiments/cli/eval"
	"aluna/minerva/experiments/cli/g3"
	"aluna/minerva/experiments/cli/lme"
	"aluna/minerva/experiments/cli/ownerprobe"
	"fmt"
	"io"
)

const help = `Usage: minerva-lab COMMAND [OPTIONS]

Laboratory tools use the same product code as minerva. Each command documents its
own inputs, output and model/storage side effects. No command uses an implicit
production store. Help opens no data and contacts no service.

Commands:
  lme           LongMemEval import, extraction and evaluation
  g3            G3 plans, answers, judges and reports
  e1            Frozen E1 extraction and evaluation
  eval          Synthetic and retrieval evaluation
  owner probe   Ten frozen windows, isolated extraction and replayable judge

Run minerva-lab owner probe --help for syntax and privacy details.
`

// RunCLI returns the selected command's original exit status.
func RunCLI(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && isHelp(args[0])) {
		fmt.Fprint(out, help)
		return 0
	}
	if args[0] == "lme" {
		return lme.RunCLI(args[1:], out, errOut)
	}
	if args[0] == "eval" {
		return evalcli.RunCLI(args[1:], out, errOut)
	}
	if args[0] == "e1" {
		return e1.RunCLI(args[1:], out, errOut)
	}
	if args[0] == "g3" {
		return g3.RunCLI(args[1:], out, errOut)
	}
	if args[0] == "owner" {
		if len(args) == 1 || (len(args) == 2 && isHelp(args[1])) {
			fmt.Fprint(out, "Usage: minerva-lab owner probe [OPTIONS]\n\n", help)
			return 0
		}
		if args[1] == "probe" {
			return ownerprobe.RunCLI(args[2:], out, errOut)
		}
	}
	fmt.Fprintln(errOut, "unknown laboratory command; run minerva-lab --help")
	return 2
}
func isHelp(s string) bool { return s == "--help" || s == "-h" }
