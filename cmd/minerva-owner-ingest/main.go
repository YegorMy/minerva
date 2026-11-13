package main

import (
	"aluna/minerva/experiments/cli/owneringest"
	"os"
)

func main() { os.Exit(owneringest.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }
