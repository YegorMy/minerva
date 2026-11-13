package main

import (
	"aluna/minerva/experiments/cli/lme"
	"os"
)

func main() { os.Exit(lme.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }
