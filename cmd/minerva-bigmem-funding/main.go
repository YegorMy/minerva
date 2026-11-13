package main

import (
	"aluna/minerva/experiments/cli/ownerfunding"
	"os"
)

func main() { os.Exit(ownerfunding.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }
