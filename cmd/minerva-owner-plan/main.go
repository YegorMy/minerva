package main

import (
	"aluna/minerva/experiments/cli/ownerplan"
	"os"
)

func main() { os.Exit(ownerplan.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }
